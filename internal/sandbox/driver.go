package sandbox

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/prometeucorp/open-litchi/internal/protocol"
)

// RuntimeType selects the virtualization backend for a sandbox instance.
type RuntimeType string

const (
	RuntimeVM        RuntimeType = "vm"
	RuntimeContainer RuntimeType = "container"
	RuntimeMicroVM   RuntimeType = "microvm"
)

// ErrUnsupported is returned when a sandbox driver does not support an optional
// capability such as snapshots or local base image management.
var ErrUnsupported = errors.New("sandbox operation unsupported by driver")

// InstanceRef is an opaque provider handle for a provisioned sandbox instance.
// ProviderMeta is persisted in environments.driver_state_json so cloud handles
// (e.g., Fly Machine ID + Volume ID, Sprites ID) survive server restarts.
type InstanceRef struct {
	ID           string            `json:"id"`
	Name         string            `json:"name"`
	Region       string            `json:"region,omitempty"`
	ProviderMeta map[string]string `json:"provider_meta,omitempty"`
}

// InstanceStatus reports the current state of a managed sandbox instance.
type InstanceStatus struct {
	Ref   InstanceRef `json:"ref"`
	State string      `json:"state"` // "running" | "stopped" | "suspended" | "missing"
	EnvID string      `json:"env_id,omitempty"`
}

// SnapshotRef is an opaque provider handle for a Golden Snapshot.
type SnapshotRef struct {
	Ref       string `json:"ref"`
	SizeBytes int64  `json:"size_bytes,omitempty"`
}

// CreateSpec defines the configuration for provisioning a new sandbox instance.
type CreateSpec struct {
	EnvID        string            // L1 environment UUID (attached to provider labels)
	Name         string            // Desired slug/instance name
	RuntimeType  RuntimeType       // vm | container | microvm
	Image        string            // Incus image alias OR OCI registry ref
	Profile      string            // Incus profile (ignored by cloud drivers)
	Region       string            // Cloud region (e.g. "gru", "iad"); empty = default
	VCPU         int
	MemoryMB     int
	DiskGB       int
	Labels       map[string]string // Always includes litchi.managed=true, litchi.env_id=<EnvID>
	BootstrapEnv map[string]string // Bridge-only bootstrap vars; NEVER user secrets
	ProviderOpts map[string]string // Optional provider tuning
}

// DriverCapabilities describes static and provider-level features of a Driver.
type DriverCapabilities struct {
	Provider          string        // "incus" | "mock" | "fly" | "sprites"
	ProviderKind      string        // "self_hosted" | "cloud"
	ElasticCapacity   bool          // true for elastic cloud backends
	SupportsSnapshots bool
	SupportsHibernate bool
	SupportsRegions   bool
	Regions           []string
	SupportedTypes    []RuntimeType
}

// Driver is the mandatory Layer 1 lifecycle and bridge interface implemented by
// every self-hosted (Incus, Mock) and cloud (Fly.io Machines, Sprites) backend.
type Driver interface {
	Name() string
	Capabilities() DriverCapabilities
	HostInfo(ctx context.Context) (*protocol.NodeCapabilities, error)
	Create(ctx context.Context, spec CreateSpec) (InstanceRef, error)
	Start(ctx context.Context, ref InstanceRef) error
	Stop(ctx context.Context, ref InstanceRef, force bool) error
	Hibernate(ctx context.Context, ref InstanceRef) error
	Resume(ctx context.Context, ref InstanceRef) error
	Delete(ctx context.Context, ref InstanceRef) error
	Inspect(ctx context.Context, ref InstanceRef) (InstanceStatus, error)
	WaitReady(ctx context.Context, ref InstanceRef, timeout time.Duration) error
	OpenBridge(ctx context.Context, ref InstanceRef) (io.ReadWriteCloser, error)
	ListManaged(ctx context.Context) ([]InstanceStatus, error)
}

// Snapshotter is optionally implemented by drivers that support Golden Snapshots
// (Incus, Mock, Fly volume snapshots, Sprites checkpoints).
type Snapshotter interface {
	CreateFromSnapshot(ctx context.Context, spec CreateSpec, sourceSnapshot string) (InstanceRef, error)
	CreateSnapshot(ctx context.Context, ref InstanceRef, snapshotName string) (SnapshotRef, error)
	DeleteSnapshot(ctx context.Context, snapshotRef string) error
}

// ImageManager is optionally implemented by local-image drivers (such as Incus)
// to inspect and import base VM images without leaking CLI calls into internal/node.
type ImageManager interface {
	CheckBaseImage(ctx context.Context, alias string) (ready bool, info string, err error)
	ImportBaseImage(ctx context.Context, tarPath, alias string) error
}
