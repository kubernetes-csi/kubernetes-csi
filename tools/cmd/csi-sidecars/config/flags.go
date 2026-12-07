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

package config

import (
	"flag"
	"time"

	attacherconfiguration "github.com/kubernetes-csi/csi-sidecars/pkg/attacher/cmd/csi-attacher/config"
)

type SnapshotterConfiguration struct {
	SnapshotNamePrefix          string
	SnapshotNameUUIDLength      int
	Threads                     int
	CSITimeout                  time.Duration
	ExtraCreateMetadata         bool
	EnableNodeDeployment        bool
	GroupSnapshotNamePrefix     string
	GroupSnapshotNameUUIDLength int
}

// AIOConfiguration holds AIO-specific flags that are not covered by
// standardflags.SidecarConfiguration (common flags like kubeconfig,
// csi-address, leader-election, kube-api-qps, etc. are registered via
// standardflags.RegisterCommonFlags).
type AIOConfiguration struct {
	Master string
	Resync time.Duration

	RetryIntervalStart time.Duration
	RetryIntervalMax   time.Duration

	// Resizer-specific per-call timeouts. Upstream external-resizer added
	// dedicated --resize-timeout/--modify-timeout flags alongside --timeout;
	// the AIO exposes them as resizer-prefixed flags.
	ResizeTimeout time.Duration
	ModifyTimeout time.Duration

	Controllers           string
	LegacyLeaseOverrides  string
	LegacyRolloutSelector string

	AttacherConfiguration    attacherconfiguration.AttacherConfiguration
	SnapshotterConfiguration SnapshotterConfiguration
}

var Configuration = AIOConfiguration{
	AttacherConfiguration:    attacherconfiguration.AttacherConfiguration{},
	SnapshotterConfiguration: SnapshotterConfiguration{},
}

// RegisterAIOFlags registers AIO-specific flags that are not part of the
// common sidecar flags provided by standardflags.RegisterCommonFlags.
func RegisterAIOFlags(flags *flag.FlagSet) {
	flags.StringVar(&Configuration.Master, "master", "", "Kubernetes API server URL override for AIO controllers and leader election.")
	flags.DurationVar(&Configuration.Resync, "resync", 10*time.Minute, "Resync interval of the controller.")
	flags.DurationVar(&Configuration.RetryIntervalStart, "retry-interval-start", time.Second, "Initial retry interval of failed create volume or deletion. It doubles with each failure, up to retry-interval-max.")
	flags.DurationVar(&Configuration.RetryIntervalMax, "retry-interval-max", 5*time.Minute, "Maximum retry interval of failed create volume or deletion.")
	flags.StringVar(&Configuration.Controllers, "controllers", "", "A comma-separated list of controllers to enable. The possible values are: [resizer,attacher,provisioner,snapshotter]")
	flags.StringVar(&Configuration.LegacyLeaseOverrides, "legacy-lease-overrides", "", "Legacy leader-election Lease overrides for migration, as controller=namespace/name pairs separated by commas.")
	flags.StringVar(&Configuration.LegacyRolloutSelector, "legacy-rollout-selector", "", "For a rolling migration, wait for matching legacy ReplicaSets to scale to zero and their Pods to disappear in the AIO Pod namespace before leader election. Requires --leader-election.")
	flags.DurationVar(&Configuration.ResizeTimeout, "resizer-resize-timeout", 10*time.Second, "Timeout for ControllerExpandVolume calls issued by the resizer controller.")
	flags.DurationVar(&Configuration.ModifyTimeout, "resizer-modify-timeout", 10*time.Second, "Timeout for ControllerModifyVolume calls issued by the resizer controller.")
}

func registerSnapshotterFlags(flags *flag.FlagSet, c *SnapshotterConfiguration, prefix string) {
	flags.StringVar(&c.SnapshotNamePrefix, prefix+"snapshot-name-prefix", "snapshot", "Prefix to apply to the name of a created snapshot.")
	flags.IntVar(&c.SnapshotNameUUIDLength, prefix+"snapshot-name-uuid-length", -1, "Truncates generated UUID of a created snapshot to this length. Defaults behavior is to NOT truncate.")
	flags.IntVar(&c.Threads, prefix+"worker-threads", 10, "Number of worker threads.")
	flags.DurationVar(&c.CSITimeout, prefix+"timeout", time.Minute, "The timeout for any RPCs to the CSI driver.")
	flags.BoolVar(&c.ExtraCreateMetadata, prefix+"extra-create-metadata", false, "If set, add snapshot metadata to plugin snapshot requests as parameters.")
	flags.BoolVar(&c.EnableNodeDeployment, prefix+"node-deployment", false, "Enables deploying the sidecar controller together with a CSI driver on nodes to manage snapshots for node-local volumes.")
	flags.StringVar(&c.GroupSnapshotNamePrefix, prefix+"groupsnapshot-name-prefix", "groupsnapshot", "Prefix to apply to the name of a created group snapshot.")
	flags.IntVar(&c.GroupSnapshotNameUUIDLength, prefix+"groupsnapshot-name-uuid-length", -1, "Truncates generated UUID of a created group snapshot. Defaults behavior is to NOT truncate.")
}

func RegisterSnapshotterFlags(flags *flag.FlagSet, c *SnapshotterConfiguration) {
	registerSnapshotterFlags(flags, c, "")
}

func RegisterSnapshotterFlagsWithPrefix(flags *flag.FlagSet, c *SnapshotterConfiguration) {
	registerSnapshotterFlags(flags, c, "snapshotter-")
}
