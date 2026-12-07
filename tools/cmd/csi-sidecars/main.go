/*
Copyright 2024 The Kubernetes Authors.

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
	goflag "flag"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kubernetes-csi/csi-lib-utils/standardflags"
	"github.com/kubernetes-csi/csi-sidecars/cmd/csi-sidecars/config"
	attacherconfig "github.com/kubernetes-csi/csi-sidecars/pkg/attacher/cmd/csi-attacher/config"
	flag "github.com/spf13/pflag"
	"k8s.io/apiserver/pkg/server"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	logsapi "k8s.io/component-base/logs/api/v1"
	"sigs.k8s.io/sig-storage-lib-external-provisioner/v13/controller"

	utilfeature "k8s.io/apiserver/pkg/util/feature"
	utilflag "k8s.io/component-base/cli/flag"
	"k8s.io/component-base/logs"
	"k8s.io/klog/v2"
)

var (
	csiEndpoint                 *string
	csiAddress                  *string
	showVersion                 *bool
	resync                      *time.Duration
	resyncPeriod                *time.Duration
	workerThreads               *int
	workers                     *int
	timeout                     *time.Duration
	operationTimeout            *time.Duration
	resizeTimeout               *time.Duration
	modifyTimeout               *time.Duration
	retryIntervalStart          *time.Duration
	retryIntervalMax            *time.Duration
	enableLeaderElection        *bool
	leaderElectionNamespace     *string
	leaderElectionLeaseDuration *time.Duration
	leaderElectionRenewDeadline *time.Duration
	leaderElectionRetryPeriod   *time.Duration
	defaultFSType               *string
	httpEndpoint                *string
	metricsAddress              *string
	metricsPath                 *string
	maxGRPCLogLength            *int
	maxEntries                  *int
	reconcileSync               *time.Duration
	attacherRetryIntervalStart  *time.Duration
	attacherRetryIntervalMax    *time.Duration

	// Snapshotter specific
	snapshotNamePrefix              *string
	snapshotNameUUIDLength          *int
	snapshotterCSITimeout           *time.Duration
	snapshotterThreads              *int
	groupSnapshotNamePrefix         *string
	groupSnapshotNameUUIDLength     *int
	snapshotterEnableNodeDeployment *bool
	snapshotterExtraCreateMetadata  *bool
)

var (

	// Provisioner specific
	kubeAPICapacityQPS             = flag.Float32("provisioner-kube-api-capacity-qps", 1, "QPS to use for storage capacity updates while communicating with the kubernetes apiserver. Defaults to 1.0.")
	kubeAPICapacityBurst           = flag.Int("provisioner-kube-api-capacity-burst", 5, "Burst to use for storage capacity updates while communicating with the kubernetes apiserver. Defaults to 5.")
	volumeNamePrefix               = flag.String("provisioner-volume-name-prefix", "pvc", "Prefix to apply to the name of a created volume.")
	volumeNameUUIDLength           = flag.Int("provisioner-volume-name-uuid-length", -1, "Truncates generated UUID of a created volume to this length. Defaults behavior is to NOT truncate.")
	finalizerThreads               = flag.Uint("provisioner-cloning-protection-threads", 1, "Number of simultaneously running threads, handling cloning finalizer removal")
	capacityThreads                = flag.Uint("provisioner-capacity-threads", 1, "Number of simultaneously running threads, handling CSIStorageCapacity objects")
	strictTopology                 = flag.Bool("provisioner-strict-topology", false, "Late binding: pass only selected node topology to CreateVolume Request, unlike default behavior of passing aggregated cluster topologies that match with topology keys of the selected node.")
	immediateTopology              = flag.Bool("provisioner-immediate-topology", true, "Immediate binding: pass aggregated cluster topologies for all nodes where the CSI driver is available (enabled, the default) or no topology requirements (if disabled).")
	extraCreateMetadata            = flag.Bool("provisioner-extra-create-metadata", false, "If set, add pv/pvc metadata to plugin create requests as parameters.")
	enableProfile                  = flag.Bool("provisioner-enable-pprof", false, "Enable pprof profiling on the TCP network address specified by --http-endpoint. The HTTP path is `/debug/pprof/`.")
	enableCapacity                 = flag.Bool("provisioner-enable-capacity", false, "This enables producing CSIStorageCapacity objects with capacity information from the driver's GetCapacity call.")
	capacityImmediateBinding       = flag.Bool("provisioner-capacity-for-immediate-binding", false, "Enables producing capacity information for storage classes with immediate binding. Not needed for the Kubernetes scheduler, maybe useful for other consumers or for debugging.")
	capacityPollInterval           = flag.Duration("provisioner-capacity-poll-interval", time.Minute, "How long the external-provisioner waits before checking for storage capacity changes.")
	capacityOwnerrefLevel          = flag.Int("provisioner-capacity-ownerref-level", 1, "The level indicates the number of objects that need to be traversed starting from the pod identified by the POD_NAME and NAMESPACE environment variables to reach the owning object for CSIStorageCapacity objects: -1 for no owner, 0 for the pod itself, 1 for a StatefulSet or DaemonSet, 2 for a Deployment, etc.")
	enableNodeDeployment           = flag.Bool("provisioner-node-deployment", false, "Enables deploying the external-provisioner together with a CSI driver on nodes to manage node-local volumes.")
	nodeDeploymentImmediateBinding = flag.Bool("provisioner-node-deployment-immediate-binding", true, "Determines whether immediate binding is supported when deployed on each node.")
	nodeDeploymentBaseDelay        = flag.Duration("provisioner-node-deployment-base-delay", 20*time.Second, "Determines how long the external-provisioner sleeps initially before trying to own a PVC with immediate binding.")
	nodeDeploymentMaxDelay         = flag.Duration("provisioner-node-deployment-max-delay", 60*time.Second, "Determines how long the external-provisioner sleeps at most before trying to own a PVC with immediate binding.")
	controllerPublishReadOnly      = flag.Bool("provisioner-controller-publish-readonly", false, "This option enables PV to be marked as readonly at controller publish volume call if PVC accessmode has been set to ROX.")
	preventVolumeModeConversion    = flag.Bool("provisioner-prevent-volume-mode-conversion", true, "Prevents an unauthorised user from modifying the volume mode when creating a PVC from an existing VolumeSnapshot.")
	snapshotOrphanSweepInterval    = flag.Duration("provisioner-snapshot-orphan-sweep-interval", 5*time.Minute, "How often to check for orphaned snapshot source-protection finalizers. Set to 0 to disable the sweep controller.")
	provisionController            *controller.ProvisionController

	// Resizer specific
	handleVolumeInUseError = flag.Bool("resizer-handle-volume-inuse-error", true, "Flag to turn on/off capability to handle volume in use error in resizer controller. Defaults to true if not set.")
	extraModifyMetadata    = flag.Bool("resizer-extra-modify-metadata", false, "If set, add pv/pvc metadata to plugin modify requests as parameters.")

	featureGates    map[string]bool
	version         = "unknown"
	processShutdown <-chan struct{}
)

// copyFlagsFromConfigToGlobalVars copies flags from standardflags.Configuration
// and config.AIOConfiguration to the global vars.
// This is a workaround until the sidecars are refactored to work with a nested config.
func copyFlagsFromConfigToGlobalVars() {
	// AIO-specific flags from config.Configuration
	resync = &config.Configuration.Resync
	resyncPeriod = &config.Configuration.Resync
	retryIntervalStart = &config.Configuration.RetryIntervalStart
	retryIntervalMax = &config.Configuration.RetryIntervalMax

	// Common flags from standardflags.Configuration
	csiEndpoint = &standardflags.Configuration.CSIAddress
	csiAddress = &standardflags.Configuration.CSIAddress
	showVersion = &standardflags.Configuration.ShowVersion
	enableLeaderElection = &standardflags.Configuration.LeaderElection
	leaderElectionNamespace = &standardflags.Configuration.LeaderElectionNamespace
	leaderElectionLeaseDuration = &standardflags.Configuration.LeaderElectionLeaseDuration
	leaderElectionRenewDeadline = &standardflags.Configuration.LeaderElectionRenewDeadline
	leaderElectionRetryPeriod = &standardflags.Configuration.LeaderElectionRetryPeriod

	httpEndpoint = &standardflags.Configuration.HttpEndpoint
	metricsAddress = &standardflags.Configuration.MetricsAddress
	metricsPath = &standardflags.Configuration.MetricsPath

	// Attacher-specific flags from config.Configuration.AttacherConfiguration
	defaultFSType = &config.Configuration.AttacherConfiguration.DefaultFSType
	workerThreads = &config.Configuration.AttacherConfiguration.WorkerThreads
	workers = &config.Configuration.AttacherConfiguration.WorkerThreads
	maxGRPCLogLength = &config.Configuration.AttacherConfiguration.MaxGRPCLogLength
	maxEntries = &config.Configuration.AttacherConfiguration.MaxEntries
	reconcileSync = &config.Configuration.AttacherConfiguration.ReconcileSync
	attacherRetryIntervalStart = &config.Configuration.AttacherConfiguration.RetryIntervalStart
	attacherRetryIntervalMax = &config.Configuration.AttacherConfiguration.RetryIntervalMax

	// TODO: define if timeout should be global or not
	timeout = &config.Configuration.AttacherConfiguration.Timeout
	operationTimeout = &config.Configuration.AttacherConfiguration.Timeout

	// Resizer-specific per-call timeouts (upstream --resize-timeout/--modify-timeout).
	resizeTimeout = &config.Configuration.ResizeTimeout
	modifyTimeout = &config.Configuration.ModifyTimeout

	// Snapshotter-specific flags
	snapshotNamePrefix = &config.Configuration.SnapshotterConfiguration.SnapshotNamePrefix
	snapshotNameUUIDLength = &config.Configuration.SnapshotterConfiguration.SnapshotNameUUIDLength
	snapshotterCSITimeout = &config.Configuration.SnapshotterConfiguration.CSITimeout
	snapshotterThreads = &config.Configuration.SnapshotterConfiguration.Threads
	snapshotterEnableNodeDeployment = &config.Configuration.SnapshotterConfiguration.EnableNodeDeployment
	groupSnapshotNamePrefix = &config.Configuration.SnapshotterConfiguration.GroupSnapshotNamePrefix
	groupSnapshotNameUUIDLength = &config.Configuration.SnapshotterConfiguration.GroupSnapshotNameUUIDLength
	snapshotterExtraCreateMetadata = &config.Configuration.SnapshotterConfiguration.ExtraCreateMetadata

}

// parseControllers parses the comma-separated --controllers value into a set of
// enabled controller names. Empty entries (from a leading/trailing/duplicate
// comma or an empty value) are ignored so that an empty string yields an empty
// set rather than a set containing "".
func parseControllers(s string) map[string]bool {
	enabled := map[string]bool{}
	for _, ctrl := range strings.Split(s, ",") {
		ctrl = strings.TrimSpace(ctrl)
		if ctrl == "" {
			continue
		}
		enabled[ctrl] = true
	}
	return enabled
}

// knownControllers is the set of controller names main() can start, i.e. the
// valid values for --controllers.
var knownControllers = map[string]bool{
	"attacher":    true,
	"provisioner": true,
	"resizer":     true,
	"snapshotter": true,
}

func knownControllerNames() []string {
	names := make([]string, 0, len(knownControllers))
	for name := range knownControllers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// validateControllers rejects an empty selection and names main() cannot start,
// so a typo or a missing --controllers fails loudly instead of running a
// process that starts no controller and silently exits.
func validateControllers(enabled map[string]bool) error {
	if len(enabled) == 0 {
		return fmt.Errorf("no controllers enabled, --controllers must list at least one of: %s", strings.Join(knownControllerNames(), ", "))
	}
	var unknown []string
	for name := range enabled {
		if !knownControllers[name] {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return fmt.Errorf("unknown controllers: %s, valid values are: %s", strings.Join(unknown, ", "), strings.Join(knownControllerNames(), ", "))
	}
	return nil
}

// buildAIOKubeConfig resolves the API server once for the election and every
// enabled controller so the Lease protects the cluster they operate on.
func buildAIOKubeConfig(opts standardflags.SidecarConfiguration, master string) (*rest.Config, error) {
	var cfg *rest.Config
	var err error
	switch {
	case opts.KubeConfig != "":
		cfg, err = clientcmd.BuildConfigFromFlags(master, opts.KubeConfig)
	case os.Getenv(clientcmd.RecommendedConfigPathEnvVar) != "":
		cfg, err = clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
			clientcmd.NewDefaultClientConfigLoadingRules(),
			&clientcmd.ConfigOverrides{ClusterInfo: clientcmdapi.Cluster{Server: master}},
		).ClientConfig()
	case master != "":
		cfg, err = clientcmd.BuildConfigFromFlags(master, "")
	default:
		cfg, err = rest.InClusterConfig()
	}
	if err != nil {
		return nil, err
	}
	cfg.QPS = float32(opts.KubeAPIQPS)
	cfg.Burst = opts.KubeAPIBurst
	return cfg, nil
}

func main() {
	flag.Var(utilflag.NewMapStringBool(&featureGates), "feature-gates", "A set of key=value pairs that describe feature gates for alpha/experimental features. "+
		"Options are:\n"+strings.Join(utilfeature.DefaultFeatureGate.KnownFeatures(), "\n"))

	klog.InitFlags(nil)
	standardflags.RegisterCommonFlags(goflag.CommandLine)
	config.RegisterAIOFlags(goflag.CommandLine)
	attacherconfig.RegisterAttacherFlagsWithPrefix(goflag.CommandLine, &config.Configuration.AttacherConfiguration)
	config.RegisterSnapshotterFlagsWithPrefix(goflag.CommandLine, &config.Configuration.SnapshotterConfiguration)
	standardflags.AddAutomaxprocs(klog.Infof)
	c := logsapi.NewLoggingConfiguration()
	logsapi.AddFlags(c, flag.CommandLine)
	flag.CommandLine.AddGoFlagSet(goflag.CommandLine)
	flag.Set("logtostderr", "true")

	logs.InitLogs()

	flag.Parse()

	copyFlagsFromConfigToGlobalVars()

	// Version is a process-level operation, not a controller startup. In
	// particular, an individual controller returning must not turn it into
	// an errgroup failure, and no controller selection is required.
	if *showVersion {
		fmt.Println(os.Args[0], version)
		return
	}

	if err := utilfeature.DefaultMutableFeatureGate.SetFromMap(featureGates); err != nil {
		klog.Fatal(err)
	}

	controllersToEnable := parseControllers(config.Configuration.Controllers)
	if err := validateControllers(controllersToEnable); err != nil {
		klog.Fatal(err)
	}
	if config.Configuration.LegacyRolloutSelector != "" && !standardflags.Configuration.LeaderElection {
		klog.Fatal("--legacy-rollout-selector requires --leader-election")
	}
	kubeClientConfig, err := buildAIOKubeConfig(standardflags.Configuration, config.Configuration.Master)
	if err != nil {
		klog.Fatalf("Failed to build AIO Kubernetes client config: %v", err)
	}

	signalShutdown := server.SetupSignalHandler()
	shutdown := make(chan struct{})
	processShutdown = shutdown
	var shutdownOnce sync.Once
	requestShutdown := func() {
		shutdownOnce.Do(func() { close(shutdown) })
	}
	go func() {
		<-signalShutdown
		requestShutdown()
	}()

	runControllers := func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		controllerResults := make(chan error, len(controllersToEnable))
		start := func(name string, run func(context.Context, *rest.Config)) {
			go func() {
				if ctx.Err() == nil {
					controllerConfig := *kubeClientConfig
					// client-go's config copies can write to the exec provider config.
					controllerConfig.ExecProvider = kubeClientConfig.ExecProvider.DeepCopy()
					run(ctx, &controllerConfig)
				}
				controllerResults <- controllerStopped(name)
			}()
		}
		stopWatching := make(chan struct{})
		go func() {
			select {
			case <-ctx.Done():
				requestShutdown()
			case <-stopWatching:
			}
		}()

		if _, ok := controllersToEnable["attacher"]; ok {
			start("Attacher", attacher_main)
		}
		if _, ok := controllersToEnable["provisioner"]; ok {
			start("Provisioner", provisioner_main)
		}
		if _, ok := controllersToEnable["resizer"]; ok {
			start("Resizer", resizer_main)
		}
		if _, ok := controllersToEnable["snapshotter"]; ok {
			start("Snapshotter", snapshotter_main)
		}
		// Wait for running controllers to drain. Initializing controllers cannot
		// start processing after shutdown and must not delay process exit.
		err := waitForControllers(processShutdown, controllerResults, requestShutdown, &controllersInElection)
		close(stopWatching)
		return err
	}

	if standardflags.Configuration.LeaderElection {
		err = runWithConsolidatedLease(context.Background(), kubeClientConfig, controllersToEnable, requestShutdown, runControllers)
	} else {
		err = runControllers(context.Background())
	}
	if err != nil {
		klog.Fatal(err)
	}
}

func waitForControllers(shutdown <-chan struct{}, results <-chan error, requestShutdown func(), active *controllerLifecycle) error {
	var exitError error
	select {
	case <-shutdown:
	case exitError = <-results:
		if exitError != nil {
			requestShutdown()
		}
	}
	active.wait()
	for {
		select {
		case err := <-results:
			if exitError == nil {
				exitError = err
			}
		default:
			return exitError
		}
	}
}

func controllerStopped(name string) error {
	select {
	case <-processShutdown:
		return nil
	default:
		return fmt.Errorf("%s stopped", name)
	}
}
