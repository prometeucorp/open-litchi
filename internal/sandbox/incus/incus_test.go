package incus

import (
	"context"
	"errors"
	"testing"

	incusclient "github.com/lxc/incus/v6/client"
	"github.com/lxc/incus/v6/shared/api"

	"github.com/prometeucorp/open-litchi/internal/sandbox"
)

func TestParseDiskSizeBytes(t *testing.T) {
	tests := []struct {
		raw     string
		want    int64
		wantErr bool
	}{
		{raw: "30GiB", want: 30 * 1024 * 1024 * 1024},
		{raw: "30 GB", want: 30 * 1000 * 1000 * 1000},
		{raw: "30720MiB", want: 30 * 1024 * 1024 * 1024},
		{raw: "25600mib", want: 25 * 1024 * 1024 * 1024},
		{raw: "30000MB", want: 30 * 1000 * 1000 * 1000},
		{raw: "1TiB", want: 1024 * 1024 * 1024 * 1024},
		{raw: "1TB", want: 1000 * 1000 * 1000 * 1000},
		{raw: "512KiB", want: 512 * 1024},
		{raw: "1000KB", want: 1000 * 1000},
		{raw: "4096B", want: 4096},
		{raw: "4096", want: 4096},
		{raw: "1.5GiB", want: 1536 * 1024 * 1024},
		{raw: "", wantErr: true},
		{raw: "0GiB", wantErr: true},
		{raw: "-10GiB", wantErr: true},
		{raw: "abc", wantErr: true},
		{raw: "30XB", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.raw, func(t *testing.T) {
			got, err := parseDiskSizeBytes(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseDiskSizeBytes(%q) = %d, want error", tc.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseDiskSizeBytes(%q) unexpected error: %v", tc.raw, err)
			}
			if got != tc.want {
				t.Fatalf("parseDiskSizeBytes(%q) = %d, want %d", tc.raw, got, tc.want)
			}
		})
	}
}

func TestResolveSnapshotRootDiskSize(t *testing.T) {
	tests := []struct {
		name        string
		requestedGB int
		sourceSize  string
		want        string
	}{
		{
			name:        "smaller request clamped to source 30GiB (no shrink)",
			requestedGB: 25,
			sourceSize:  "30GiB",
			want:        "30GiB",
		},
		{
			name:        "equal request preserves 30GiB",
			requestedGB: 30,
			sourceSize:  "30GiB",
			want:        "30GiB",
		},
		{
			name:        "larger request grows to 40GiB",
			requestedGB: 40,
			sourceSize:  "30GiB",
			want:        "40GiB",
		},
		{
			name:        "zero request inherits known source size",
			requestedGB: 0,
			sourceSize:  "30GiB",
			want:        "30GiB",
		},
		{
			name:        "zero request with unknown source size omits device override",
			requestedGB: 0,
			sourceSize:  "",
			want:        "",
		},
		{
			name:        "explicit request with unknown source size applies requested GiB",
			requestedGB: 25,
			sourceSize:  "",
			want:        "25GiB",
		},
		{
			name:        "MiB source size prevents shrink on smaller GiB request",
			requestedGB: 25,
			sourceSize:  "30720MiB",
			want:        "30720MiB",
		},
		{
			name:        "MiB source size allows grow on larger GiB request",
			requestedGB: 40,
			sourceSize:  "30720MiB",
			want:        "40GiB",
		},
		{
			name:        "decimal GB source prevents shrink when 25GiB < 30GB",
			requestedGB: 25,
			sourceSize:  "30GB",
			want:        "30GB",
		},
		{
			name:        "decimal GB source allows grow when 30GiB > 30GB",
			requestedGB: 30,
			sourceSize:  "30GB",
			want:        "30GiB",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveSnapshotRootDiskSize(tc.requestedGB, tc.sourceSize)
			if got != tc.want {
				t.Fatalf("resolveSnapshotRootDiskSize(%d, %q) = %q, want %q", tc.requestedGB, tc.sourceSize, got, tc.want)
			}
		})
	}
}

type fakeOperation struct {
	incusclient.Operation
	waitErr error
}

func (f *fakeOperation) WaitContext(ctx context.Context) error {
	return f.waitErr
}

type fakeInstanceServer struct {
	incusclient.InstanceServer

	snapshots map[string]*api.InstanceSnapshot
	instances map[string]*api.Instance
	profiles  map[string]*api.Profile
	pools     []string

	createdReqs []api.InstancesPost
}

func (f *fakeInstanceServer) GetInstanceSnapshot(instanceName, name string) (*api.InstanceSnapshot, string, error) {
	if snap, ok := f.snapshots[instanceName+"/"+name]; ok {
		return snap, "", nil
	}
	return nil, "", errors.New("snapshot not found")
}

func (f *fakeInstanceServer) GetInstance(name string) (*api.Instance, string, error) {
	if inst, ok := f.instances[name]; ok {
		return inst, "", nil
	}
	return nil, "", errors.New("instance not found")
}

func (f *fakeInstanceServer) GetProfile(name string) (*api.Profile, string, error) {
	if prof, ok := f.profiles[name]; ok {
		return prof, "", nil
	}
	return nil, "", errors.New("profile not found")
}

func (f *fakeInstanceServer) GetStoragePoolNames() ([]string, error) {
	return f.pools, nil
}

func (f *fakeInstanceServer) CreateInstance(req api.InstancesPost) (incusclient.Operation, error) {
	f.createdReqs = append(f.createdReqs, req)
	return &fakeOperation{}, nil
}

func TestCreateFromSnapshotDiskSizeHandling(t *testing.T) {
	const (
		tplName  = "litchi-tpl-fdab8233-825-773f7b60a826"
		snapName = "snap-773f7b60a826"
		snapRef  = tplName + "/" + snapName
	)

	newServer := func() *fakeInstanceServer {
		return &fakeInstanceServer{
			snapshots: map[string]*api.InstanceSnapshot{
				snapRef: {
					Name:     snapName,
					Profiles: []string{"litchi-isolated"},
					Devices: api.DevicesMap{
						"root": {
							"type": "disk",
							"path": "/",
							"pool": "litchi-pool",
							"size": "30GiB",
						},
					},
					ExpandedDevices: api.DevicesMap{
						"root": {
							"type": "disk",
							"path": "/",
							"pool": "litchi-pool",
							"size": "30GiB",
						},
					},
				},
			},
			instances: map[string]*api.Instance{
				tplName: {
					Name: tplName,
					InstancePut: api.InstancePut{
						Profiles: []string{"litchi-isolated"},
						Devices: api.DevicesMap{
							"root": {
								"type": "disk",
								"path": "/",
								"pool": "litchi-pool",
								"size": "30GiB",
							},
						},
					},
					ExpandedDevices: api.DevicesMap{
						"root": {
							"type": "disk",
							"path": "/",
							"pool": "litchi-pool",
							"size": "30GiB",
						},
					},
				},
			},
			profiles: map[string]*api.Profile{
				"litchi-isolated": {
					Name: "litchi-isolated",
					ProfilePut: api.ProfilePut{
						Devices: api.DevicesMap{
							"root": {
								"type": "disk",
								"path": "/",
								"pool": "litchi-pool",
								"size": "25GiB",
							},
						},
					},
				},
			},
			pools: []string{"litchi-pool"},
		}
	}

	t.Run("25GiB request against 30GiB snapshot clamps to 30GiB", func(t *testing.T) {
		srv := newServer()
		drv := &Driver{client: srv}

		err := drv.CreateFromSnapshot(context.Background(), sandbox.CreateSpec{
			Name:        "litchi-sess-1",
			RuntimeType: sandbox.RuntimeVM,
			Profile:     "litchi-isolated",
			VCPU:        4,
			MemoryMB:    6144,
			DiskGB:      25,
		}, snapRef)
		if err != nil {
			t.Fatalf("CreateFromSnapshot failed: %v", err)
		}
		if len(srv.createdReqs) != 1 {
			t.Fatalf("got %d CreateInstance calls, want 1", len(srv.createdReqs))
		}
		root := srv.createdReqs[0].Devices["root"]
		if root["size"] != "30GiB" {
			t.Fatalf("root size = %q, want %q", root["size"], "30GiB")
		}
		if root["pool"] != "litchi-pool" {
			t.Fatalf("root pool = %q, want %q", root["pool"], "litchi-pool")
		}
	})

	t.Run("40GiB request against 30GiB snapshot grows to 40GiB", func(t *testing.T) {
		srv := newServer()
		drv := &Driver{client: srv}

		err := drv.CreateFromSnapshot(context.Background(), sandbox.CreateSpec{
			Name:        "litchi-sess-2",
			RuntimeType: sandbox.RuntimeVM,
			Profile:     "litchi-isolated",
			VCPU:        4,
			MemoryMB:    6144,
			DiskGB:      40,
		}, snapRef)
		if err != nil {
			t.Fatalf("CreateFromSnapshot failed: %v", err)
		}
		root := srv.createdReqs[0].Devices["root"]
		if root["size"] != "40GiB" {
			t.Fatalf("root size = %q, want %q", root["size"], "40GiB")
		}
	})

	t.Run("0 request against 30GiB snapshot preserves 30GiB over smaller 25GiB profile", func(t *testing.T) {
		srv := newServer()
		drv := &Driver{client: srv}

		err := drv.CreateFromSnapshot(context.Background(), sandbox.CreateSpec{
			Name:        "litchi-sess-3",
			RuntimeType: sandbox.RuntimeVM,
			Profile:     "litchi-isolated",
			DiskGB:      0,
		}, snapRef)
		if err != nil {
			t.Fatalf("CreateFromSnapshot failed: %v", err)
		}
		root := srv.createdReqs[0].Devices["root"]
		if root["size"] != "30GiB" {
			t.Fatalf("root size = %q, want %q", root["size"], "30GiB")
		}
	})

	t.Run("0 request with no source or profile size omits root device override", func(t *testing.T) {
		srv := &fakeInstanceServer{
			instances: map[string]*api.Instance{
				"tpl-unsized": {
					Name: "tpl-unsized",
					InstancePut: api.InstancePut{
						Profiles: []string{"default"},
					},
				},
			},
			profiles: map[string]*api.Profile{
				"default": {
					Name: "default",
					ProfilePut: api.ProfilePut{
						Devices: api.DevicesMap{
							"root": {
								"type": "disk",
								"path": "/",
								"pool": "default",
							},
						},
					},
				},
			},
		}
		drv := &Driver{client: srv}

		err := drv.CreateFromSnapshot(context.Background(), sandbox.CreateSpec{
			Name:        "litchi-sess-4",
			RuntimeType: sandbox.RuntimeVM,
			Profile:     "default",
			DiskGB:      0,
		}, "tpl-unsized/snap-1")
		if err != nil {
			t.Fatalf("CreateFromSnapshot failed: %v", err)
		}
		if len(srv.createdReqs[0].Devices) != 0 {
			t.Fatalf("expected omitted devices (inherit), got %#v", srv.createdReqs[0].Devices)
		}
	})

	t.Run("falls back to template instance and profile when snapshot lookup fails", func(t *testing.T) {
		srv := newServer()
		delete(srv.snapshots, snapRef)
		drv := &Driver{client: srv}

		err := drv.CreateFromSnapshot(context.Background(), sandbox.CreateSpec{
			Name:        "litchi-sess-5",
			RuntimeType: sandbox.RuntimeVM,
			Profile:     "litchi-isolated",
			DiskGB:      20,
		}, snapRef)
		if err != nil {
			t.Fatalf("CreateFromSnapshot failed: %v", err)
		}
		root := srv.createdReqs[0].Devices["root"]
		if root["size"] != "30GiB" {
			t.Fatalf("root size = %q, want %q", root["size"], "30GiB")
		}
	})

	t.Run("falls back to source profile root size when instance devices omit size", func(t *testing.T) {
		srv := &fakeInstanceServer{
			instances: map[string]*api.Instance{
				"tpl-profile-sized": {
					Name: "tpl-profile-sized",
					InstancePut: api.InstancePut{
						Profiles: []string{"big-disk-profile"},
					},
				},
			},
			profiles: map[string]*api.Profile{
				"big-disk-profile": {
					Name: "big-disk-profile",
					ProfilePut: api.ProfilePut{
						Devices: api.DevicesMap{
							"root": {
								"type": "disk",
								"path": "/",
								"pool": "litchi-pool",
								"size": "35GiB",
							},
						},
					},
				},
				"litchi-isolated": {
					Name: "litchi-isolated",
					ProfilePut: api.ProfilePut{
						Devices: api.DevicesMap{
							"root": {
								"type": "disk",
								"path": "/",
								"pool": "litchi-pool",
								"size": "25GiB",
							},
						},
					},
				},
			},
		}
		drv := &Driver{client: srv}

		err := drv.CreateFromSnapshot(context.Background(), sandbox.CreateSpec{
			Name:        "litchi-sess-6",
			RuntimeType: sandbox.RuntimeVM,
			Profile:     "litchi-isolated",
			DiskGB:      25,
		}, "tpl-profile-sized/snap-1")
		if err != nil {
			t.Fatalf("CreateFromSnapshot failed: %v", err)
		}
		root := srv.createdReqs[0].Devices["root"]
		if root["size"] != "35GiB" {
			t.Fatalf("root size = %q, want %q", root["size"], "35GiB")
		}
	})
}
