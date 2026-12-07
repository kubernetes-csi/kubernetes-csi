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
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	csileaderelection "github.com/kubernetes-csi/csi-lib-utils/leaderelection"
	"github.com/kubernetes-csi/csi-lib-utils/standardflags"
	"github.com/kubernetes-csi/csi-sidecars/cmd/csi-sidecars/config"
	"github.com/kubernetes-csi/csi-sidecars/pkg/attacher/pkg/features"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	clientleaderelection "k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
)

type leaseRef struct {
	namespace string
	name      string
}

// Initialize all controllers before advertising a healthy standby. Their workers
// remain behind the leadership barrier until every required Lease is held.
func runWithConsolidatedLease(ctx context.Context, kubeConfig *rest.Config, enabled map[string]bool, requestShutdown func(), run func(context.Context, *controllerStartup) error) error {
	opts := standardflags.Configuration
	client, err := kubernetes.NewForConfig(kubeConfig)
	if err != nil {
		return fmt.Errorf("create leader election client: %w", err)
	}
	startup := &controllerStartup{initialized: make(chan string), ready: make(chan struct{}), leading: make(chan struct{})}
	watchdogs := make([]*clientleaderelection.HealthzAdaptor, len(enabled)+1)
	for i := range watchdogs {
		watchdogs[i] = clientleaderelection.NewLeaderHealthzAdaptor(csileaderelection.DefaultHealthCheckTimeout)
	}
	if opts.HttpEndpoint != "" {
		if opts.MetricsAddress != "" || opts.MetricsPath == csileaderelection.HealthCheckerAddress {
			return fmt.Errorf("--http-endpoint requires a distinct metrics path and an empty --metrics-address")
		}
		if err := sharedHTTP.listenForElection(opts.HttpEndpoint, startup.ready, watchdogs); err != nil {
			return err
		}
	}

	done := make(chan error, 1)
	go func() { done <- run(ctx, startup) }()
	var driver string
	for range enabled {
		select {
		case name := <-startup.initialized:
			if driver != "" && driver != name {
				return fmt.Errorf("controllers reported different CSI driver names %q and %q", driver, name)
			}
			driver = name
		case err := <-done:
			return err
		}
	}
	namespace := opts.LeaderElectionNamespace
	if namespace == "" {
		namespace = defaultLeaderElectionNamespace()
	}
	consolidated := leaseRef{namespace: namespace, name: sanitizeLeaderElectionName("csi-sidecars-" + driver)}
	legacy, err := legacyLeaseRefs(driver, namespace, enabled, config.Configuration.LegacyLeaseOverrides)
	if err != nil {
		return err
	}
	hostname, err := os.Hostname()
	if err != nil {
		return err
	}
	identity := sanitizeLeaderElectionName(hostname + "-" + string(uuid.NewUUID()))
	refs := append([]leaseRef{consolidated}, legacy...)
	locks := make([]resourcelock.Interface, len(refs))
	for i, ref := range refs {
		var labels map[string]string
		if i == 0 {
			labels = opts.LeaderElectionLabels
		} else if ref == consolidated {
			return fmt.Errorf("legacy Lease %s/%s equals the consolidated Lease", ref.namespace, ref.name)
		}
		locks[i], err = newLeaseLock(client, ref, identity, labels)
		if err != nil {
			return err
		}
	}
	return holdControllerLeases(ctx, locks, watchdogs, opts, startup, done, requestShutdown)
}

// Take the consolidated Lease first, then the standalone Leases in controller
// order. Earlier electors keep renewing while a later lock has an old holder.
func holdControllerLeases(ctx context.Context, locks []resourcelock.Interface, watchdogs []*clientleaderelection.HealthzAdaptor, opts standardflags.SidecarConfiguration, startup *controllerStartup, done <-chan error, requestShutdown func()) error {
	electionCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	lost := make(chan error, len(locks))
	acquired := make(chan struct{}, len(locks))
	electors := make([]*clientleaderelection.LeaderElector, len(locks))
	for i, lock := range locks {
		cfg := controllerElectionConfig(lock, opts, watchdogs[i], clientleaderelection.LeaderCallbacks{
			OnStartedLeading: func(context.Context) { acquired <- struct{}{} },
			OnStoppedLeading: func() {
				if electionCtx.Err() == nil {
					lost <- fmt.Errorf("lost controller Lease %s", lock.Describe())
					requestShutdown()
				}
			},
		})
		elector, err := clientleaderelection.NewLeaderElector(cfg)
		if err != nil {
			return err
		}
		watchdogs[i].SetLeaderElection(elector)
		electors[i] = elector
	}
	close(startup.ready)

	var elections sync.WaitGroup
	afterDrain := func(result error) error {
		cancel()
		elections.Wait()
		select {
		case err := <-lost:
			return err
		default:
		}
		if utilfeature.DefaultFeatureGate.Enabled(features.ReleaseLeaderElectionOnExit) {
			for i := len(locks) - 1; i >= 0; i-- {
				if electors[i].IsLeader() {
					result = errors.Join(result, releaseControllerLease(locks[i], opts.LeaderElectionRenewDeadline))
				}
			}
		}
		return result
	}
	for _, elector := range electors {
		elections.Go(func() { elector.Run(electionCtx) })
		select {
		case <-acquired:
		case err := <-lost:
			return err
		case result := <-done:
			return afterDrain(result)
		}
	}
	close(startup.leading)
	select {
	case result := <-done:
		return afterDrain(result)
	case err := <-lost:
		return err
	}
}

func controllerElectionConfig(lock resourcelock.Interface, opts standardflags.SidecarConfiguration, healthCheck *clientleaderelection.HealthzAdaptor, callbacks clientleaderelection.LeaderCallbacks) clientleaderelection.LeaderElectionConfig {
	return clientleaderelection.LeaderElectionConfig{
		Lock:          lock,
		LeaseDuration: opts.LeaderElectionLeaseDuration,
		RenewDeadline: opts.LeaderElectionRenewDeadline,
		RetryPeriod:   opts.LeaderElectionRetryPeriod,
		// client-go also releases on renewal failure, before the controller stops.
		ReleaseOnCancel: false,
		WatchDog:        healthCheck,
		Callbacks:       callbacks,
	}
}

func releaseControllerLease(lock resourcelock.Interface, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	record, _, err := lock.Get(ctx)
	if err != nil {
		return fmt.Errorf("read controller Lease for release: %w", err)
	}
	if record.HolderIdentity != lock.Identity() {
		return nil
	}
	// Update uses the version read above, so a new holder cannot be overwritten.
	record.HolderIdentity = ""
	record.LeaseDurationSeconds = 1
	record.RenewTime = metav1.Now()
	if err := lock.Update(ctx, *record); err != nil {
		return fmt.Errorf("release controller Lease: %w", err)
	}
	return nil
}

func newLeaseLock(client kubernetes.Interface, ref leaseRef, identity string, labels map[string]string) (resourcelock.Interface, error) {
	lock, err := resourcelock.NewWithLabels(resourcelock.LeasesResourceLock, ref.namespace, ref.name,
		client.CoreV1(), client.CoordinationV1(), resourcelock.ResourceLockConfig{Identity: identity}, labels)
	if err != nil {
		return nil, fmt.Errorf("create Lease lock %s/%s: %w", ref.namespace, ref.name, err)
	}
	return lock, nil
}

func legacyLeaseRefs(driverName, namespace string, enabled map[string]bool, overrides string) ([]leaseRef, error) {
	configured := map[string]leaseRef{}
	if overrides != "" {
		for _, entry := range strings.Split(overrides, ",") {
			controller, location, ok := strings.Cut(entry, "=")
			ns, name, hasSlash := strings.Cut(location, "/")
			if !ok || !hasSlash || ns == "" || name == "" || strings.Contains(name, "/") || !enabled[controller] {
				return nil, fmt.Errorf("invalid legacy Lease override %q: expected enabled-controller=namespace/name", entry)
			}
			if _, exists := configured[controller]; exists {
				return nil, fmt.Errorf("duplicate legacy Lease override for %s", controller)
			}
			configured[controller] = leaseRef{namespace: ns, name: name}
		}
	}

	defaults := map[string]string{
		"attacher":    "external-attacher-leader-" + driverName,
		"provisioner": strings.ReplaceAll(driverName, "/", "-"),
		"resizer":     "external-resizer-" + sanitizeLeaderElectionName(driverName),
		"snapshotter": "external-snapshotter-leader-" + strings.ReplaceAll(driverName, "/", "-"),
	}
	var names []string
	for name := range enabled {
		names = append(names, name)
	}
	sort.Strings(names)
	refs := make([]leaseRef, 0, len(names))
	seen := map[leaseRef]bool{}
	for _, controller := range names {
		ref, ok := configured[controller]
		if !ok {
			ref = leaseRef{namespace: namespace, name: sanitizeLeaderElectionName(defaults[controller])}
		}
		if seen[ref] {
			return nil, fmt.Errorf("multiple controllers use legacy Lease %s/%s", ref.namespace, ref.name)
		}
		seen[ref] = true
		refs = append(refs, ref)
	}
	return refs, nil
}
