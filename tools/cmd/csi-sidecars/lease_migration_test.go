/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kubernetes-csi/csi-lib-utils/standardflags"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"
	clientleaderelection "k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
)

func TestLegacyLeaseRefs(t *testing.T) {
	enabled := map[string]bool{"attacher": true, "provisioner": true, "resizer": true, "snapshotter": true}
	want := []leaseRef{
		{namespace: "csi", name: "external-attacher-leader-example-csi-io"},
		{namespace: "csi", name: "example-csi-io"},
		{namespace: "csi", name: "external-resizer-example-csi-io"},
		{namespace: "csi", name: "external-snapshotter-leader-example-csi-io"},
	}
	got, err := legacyLeaseRefs("example.csi.io", "csi", enabled, "")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("default legacy Leases = %#v, want %#v", got, want)
	}

	got, err = legacyLeaseRefs("example.csi.io", "csi", enabled, "attacher=old-namespace/custom-attacher,resizer=another-namespace/custom-resizer")
	if err != nil {
		t.Fatal(err)
	}
	want[0] = leaseRef{namespace: "old-namespace", name: "custom-attacher"}
	want[2] = leaseRef{namespace: "another-namespace", name: "custom-resizer"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("overridden legacy Leases = %#v, want %#v", got, want)
	}

	for _, overrides := range []string{
		"attacher=old-namespace/custom,attacher=old-namespace/other",
		"attacher=missing-name",
		"other=old-namespace/custom",
		"attacher=old-namespace/shared,resizer=old-namespace/shared",
	} {
		if _, err := legacyLeaseRefs("example.csi.io", "csi", enabled, overrides); err == nil {
			t.Errorf("accepted invalid legacy Lease overrides %q", overrides)
		}
	}
}

func migrationTestOptions() standardflags.SidecarConfiguration {
	return standardflags.SidecarConfiguration{
		LeaderElectionLeaseDuration: 2 * time.Second,
		LeaderElectionRenewDeadline: time.Second,
		LeaderElectionRetryPeriod:   20 * time.Millisecond,
	}
}

func migrationTestLease(ref leaseRef, holder, marker string) *coordinationv1.Lease {
	duration := int32(30)
	lease := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Namespace: ref.namespace, Name: ref.name},
		Spec: coordinationv1.LeaseSpec{
			HolderIdentity:       &holder,
			LeaseDurationSeconds: &duration,
			RenewTime:            &metav1.MicroTime{Time: time.Now()},
		},
	}
	if marker != "" {
		lease.Annotations = map[string]string{"aio.csi.k8s.io/migration-status": marker}
	}
	return lease
}

func TestConsolidatedLeaseIsNotReleasedOnRenewalFailure(t *testing.T) {
	ref := leaseRef{namespace: "csi", name: "aio"}
	client := fake.NewClientset()
	lock, err := newLeaseLock(client, ref, "leader", nil)
	if err != nil {
		t.Fatal(err)
	}
	var failRenew atomic.Bool
	client.PrependReactor("update", "leases", func(action clienttesting.Action) (bool, runtime.Object, error) {
		lease := action.(clienttesting.UpdateAction).GetObject().(*coordinationv1.Lease)
		if failRenew.Load() && lease.Spec.HolderIdentity != nil && *lease.Spec.HolderIdentity != "" {
			return true, nil, errors.New("renewal unavailable")
		}
		return false, nil, nil
	})
	opts := migrationTestOptions()
	opts.LeaderElectionRenewDeadline = 300 * time.Millisecond
	started := make(chan struct{})
	stopped := make(chan struct{})
	drained := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		clientleaderelection.RunOrDie(context.Background(), controllerElectionConfig(lock, opts, nil,
			clientleaderelection.LeaderCallbacks{
				OnStartedLeading: func(ctx context.Context) {
					close(started)
					<-ctx.Done()
					<-drained
				},
				OnStoppedLeading: func() { close(stopped) },
			}))
	}()
	awaitElectionEvent(t, "consolidated leader", started)
	failRenew.Store(true)
	awaitElectionEvent(t, "renewal failure", stopped)
	lease, err := client.CoordinationV1().Leases(ref.namespace).Get(context.Background(), ref.name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity != "leader" {
		t.Fatalf("Lease released before controller drain: %#v", lease.Spec.HolderIdentity)
	}
	close(drained)
	awaitElectionEvent(t, "election exit", finished)
}

func TestReleaseConsolidatedLease(t *testing.T) {
	ref := leaseRef{namespace: "csi", name: "aio"}
	for _, holder := range []string{"leader", "other"} {
		t.Run(holder, func(t *testing.T) {
			client := fake.NewClientset(migrationTestLease(ref, holder, "completed"))
			lock, err := newLeaseLock(client, ref, "leader", nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := releaseControllerLease(lock, time.Second); err != nil {
				t.Fatal(err)
			}
			lease, err := client.CoordinationV1().Leases(ref.namespace).Get(context.Background(), ref.name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			want := holder
			if holder == "leader" {
				want = ""
			}
			if lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity != want || lease.Annotations["aio.csi.k8s.io/migration-status"] != "completed" {
				t.Fatalf("unexpected released Lease: %#v", lease)
			}
		})
	}
}

func TestStandbyProbeWaitsForEveryController(t *testing.T) {
	previousHTTP, previousOptions := sharedHTTP, standardflags.Configuration
	sharedHTTP = &aioHTTPEndpoint{}
	standardflags.Configuration = migrationTestOptions()
	standardflags.Configuration.HttpEndpoint = "127.0.0.1:0"
	standardflags.Configuration.MetricsPath = "/metrics"
	defer func() {
		if sharedHTTP.listener != nil {
			sharedHTTP.listener.Close()
		}
		sharedHTTP, standardflags.Configuration = previousHTTP, previousOptions
	}()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer api.Close()

	started := make(chan *controllerStartup, 1)
	stop := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		result <- runWithConsolidatedLease(context.Background(), &rest.Config{Host: api.URL},
			map[string]bool{"attacher": true, "resizer": true}, func() {}, func(_ context.Context, s *controllerStartup) error {
				started <- s
				<-stop
				return nil
			})
	}()
	var s *controllerStartup
	select {
	case s = <-started:
	case err := <-result:
		t.Fatalf("startup failed: %v", err)
	}
	defer func() {
		close(stop)
		if err := <-result; err != nil {
			t.Error(err)
		}
	}()
	check := func(want int) {
		t.Helper()
		resp, err := http.Get("http://" + sharedHTTP.listener.Addr().String() + "/healthz/leader-election")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("probe status = %d, want %d", resp.StatusCode, want)
		}
	}
	s.initialized <- "example.csi"
	check(http.StatusServiceUnavailable)
	s.initialized <- "example.csi"
	awaitElectionEvent(t, "initialized standby", s.ready)
	check(http.StatusOK)
	select {
	case <-s.leading:
		t.Fatal("workers started without leadership")
	default:
	}
}

func TestHoldControllerLeases(t *testing.T) {
	for _, loseLegacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("loseLegacy=%t", loseLegacy), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			const ns = "csi"
			legacy := migrationTestLease(leaseRef{ns, "legacy"}, "standalone", "")
			client := fake.NewClientset(legacy)
			var locks []resourcelock.Interface
			var watchdogs []*clientleaderelection.HealthzAdaptor
			for _, name := range []string{"aio", "legacy"} {
				lock, err := newLeaseLock(client, leaseRef{ns, name}, "aio-pod", nil)
				if err != nil {
					t.Fatal(err)
				}
				locks = append(locks, lock)
				watchdogs = append(watchdogs, clientleaderelection.NewLeaderHealthzAdaptor(time.Second))
			}
			var failRenew atomic.Bool
			client.PrependReactor("update", "leases", func(action clienttesting.Action) (bool, runtime.Object, error) {
				lease := action.(clienttesting.UpdateAction).GetObject().(*coordinationv1.Lease)
				if failRenew.Load() && lease.Name == "legacy" {
					return true, nil, errors.New("legacy renewal failed")
				}
				return false, nil, nil
			})
			startup := &controllerStartup{ready: make(chan struct{}), leading: make(chan struct{})}
			done := make(chan error, 1)
			stopped := make(chan struct{})
			var shutdown sync.Once
			result := make(chan error, 1)
			go func() {
				result <- holdControllerLeases(ctx, locks, watchdogs, migrationTestOptions(), startup, done, func() {
					shutdown.Do(func() { close(stopped) })
				})
			}()
			awaitElectionEvent(t, "standby readiness", startup.ready)
			leases := client.CoordinationV1().Leases(ns)
			err := wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(ctx context.Context) (bool, error) {
				aio, err := leases.Get(ctx, "aio", metav1.GetOptions{})
				return err == nil && aio.Spec.HolderIdentity != nil && *aio.Spec.HolderIdentity == "aio-pod", nil
			})
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-startup.leading:
				t.Fatal("workers started while the standalone holder was active")
			default:
			}
			empty := ""
			legacy.Spec.HolderIdentity = &empty
			if _, err := leases.Update(ctx, legacy, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			awaitElectionEvent(t, "all Leases held", startup.leading)
			if loseLegacy {
				failRenew.Store(true)
				awaitElectionEvent(t, "shutdown on legacy Lease loss", stopped)
			} else {
				done <- nil // workers have drained
			}
			select {
			case err := <-result:
				if loseLegacy && (err == nil || !strings.Contains(err.Error(), "legacy")) || !loseLegacy && err != nil {
					t.Fatalf("unexpected election result: %v", err)
				}
			case <-ctx.Done():
				t.Fatal("election did not return")
			}
		})
	}
}
