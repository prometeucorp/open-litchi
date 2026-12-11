package sandbox

import (
	"context"
	"io"
	"time"

	"github.com/prometeucorp/open-litchi/internal/protocol"
)

// RuntimeType selects the virtualization backend for a sandbox instance.
type RuntimeType string

const (
	RuntimeVM        RuntimeType = "vm"
	RuntimeContainer RuntimeType = "container"
)

// CreateSpec defines the configuration for creating a new sandbox instance.
type CreateSpec struct {
	Name        string
	RuntimeType RuntimeType
	ImageAlias  string
	Profile     string
	VCPU        int
	MemoryMB    int
	DiskGB      int
}

// Driver abstracts lifecycle, snapshot, hibernation, and bridge operations over
// sandbox runtimes such as Incus (VM / system container) or local mock sandboxes.
type Driver interface {
	Name() string
	HostInfo(ctx context.Context) (*protocol.NodeCapabilities, error)
	Create(ctx context.Context, spec CreateSpec) error
	CreateFromSnapshot(ctx context.Context, spec CreateSpec, sourceSnapshot string) error
	CreateSnapshot(ctx context.Context, instanceName, snapshotName string) error
	DeleteSnapshot(ctx context.Context, instanceName, snapshotName string) error
	Start(ctx context.Context, name string) error
	Stop(ctx context.Context, name string, force bool) error
	Hibernate(ctx context.Context, name string) error
	Resume(ctx context.Context, name string) error
	Delete(ctx context.Context, name string) error
	WaitReady(ctx context.Context, name string, timeout time.Duration) error
	OpenBridge(ctx context.Context, name string) (io.ReadWriteCloser, error)
	ListManaged(ctx context.Context) ([]string, error)
}
