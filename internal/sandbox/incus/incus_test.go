package incus

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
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
		{name: "smaller request clamped to source 30GiB (no shrink)", requestedGB: 25, sourceSize: "30GiB", want: "30GiB"},
		{name: "equal request preserves 30GiB", requestedGB: 30, sourceSize: "30GiB", want: "30GiB"},
		{name: "larger request grows to 40GiB", requestedGB: 40, sourceSize: "30GiB", want: "40GiB"},
		{name: "zero request inherits known source size", requestedGB: 0, sourceSize: "30GiB", want: "30GiB"},
		{name: "zero request with unknown source size omits device override", requestedGB: 0, sourceSize: "", want: ""},
		{name: "explicit request with unknown source size applies requested GiB", requestedGB: 25, sourceSize: "", want: "25GiB"},
		{name: "MiB source size prevents shrink on smaller GiB request", requestedGB: 25, sourceSize: "30720MiB", want: "30720MiB"},
		{name: "MiB source size allows grow on larger GiB request", requestedGB: 40, sourceSize: "30720MiB", want: "40GiB"},
		{name: "decimal GB source prevents shrink when 25GiB < 30GB", requestedGB: 25, sourceSize: "30GB", want: "30GB"},
		{name: "decimal GB source allows grow when 30GiB > 30GB", requestedGB: 30, sourceSize: "30GB", want: "30GiB"},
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
	aliases   map[string]*api.ImageAliasesEntry
	images    map[string]*api.Image
	pools     []string

	createdReqs []api.InstancesPost
	deletedSnap []string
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

func (f *fakeInstanceServer) GetInstances(_ api.InstanceType) ([]api.Instance, error) {
	out := make([]api.Instance, 0, len(f.instances))
	for _, inst := range f.instances {
		out = append(out, *inst)
	}
	return out, nil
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

func (f *fakeInstanceServer) CreateInstanceSnapshot(instanceName string, snap api.InstanceSnapshotsPost) (incusclient.Operation, error) {
	if f.snapshots == nil {
		f.snapshots = make(map[string]*api.InstanceSnapshot)
	}
	f.snapshots[instanceName+"/"+snap.Name] = &api.InstanceSnapshot{Name: snap.Name, Size: 1024}
	return &fakeOperation{}, nil
}

func (f *fakeInstanceServer) DeleteInstanceSnapshot(instanceName, name string) (incusclient.Operation, error) {
	f.deletedSnap = append(f.deletedSnap, instanceName+"/"+name)
	delete(f.snapshots, instanceName+"/"+name)
	return &fakeOperation{}, nil
}

func (f *fakeInstanceServer) GetImageAlias(name string) (*api.ImageAliasesEntry, string, error) {
	if a, ok := f.aliases[name]; ok {
		return a, "", nil
	}
	return nil, "", errors.New("not found")
}

func (f *fakeInstanceServer) GetImage(fingerprint string) (*api.Image, string, error) {
	if img, ok := f.images[fingerprint]; ok {
		return img, "", nil
	}
	return nil, "", errors.New("not found")
}

func TestCreateFromSnapshotDiskSizeHandlingAndEnvIDLabels(t *testing.T) {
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
						"root": {"type": "disk", "path": "/", "pool": "litchi-pool", "size": "30GiB"},
					},
					ExpandedDevices: api.DevicesMap{
						"root": {"type": "disk", "path": "/", "pool": "litchi-pool", "size": "30GiB"},
					},
				},
			},
			instances: map[string]*api.Instance{
				tplName: {
					Name: tplName,
					InstancePut: api.InstancePut{
						Profiles: []string{"litchi-isolated"},
						Devices: api.DevicesMap{
							"root": {"type": "disk", "path": "/", "pool": "litchi-pool", "size": "30GiB"},
						},
					},
					ExpandedDevices: api.DevicesMap{
						"root": {"type": "disk", "path": "/", "pool": "litchi-pool", "size": "30GiB"},
					},
				},
			},
			profiles: map[string]*api.Profile{
				"litchi-isolated": {
					Name: "litchi-isolated",
					ProfilePut: api.ProfilePut{
						Devices: api.DevicesMap{
							"root": {"type": "disk", "path": "/", "pool": "litchi-pool", "size": "25GiB"},
						},
					},
				},
			},
			pools: []string{"litchi-pool"},
		}
	}

	t.Run("25GiB request against 30GiB snapshot clamps to 30GiB and persists env_id", func(t *testing.T) {
		srv := newServer()
		drv := &Driver{client: srv}

		ref, err := drv.CreateFromSnapshot(context.Background(), sandbox.CreateSpec{
			EnvID:       "env-uuid-123",
			Name:        "litchi-env-1",
			RuntimeType: sandbox.RuntimeVM,
			Profile:     "litchi-isolated",
			VCPU:        4,
			MemoryMB:    6144,
			DiskGB:      25,
			Labels:      map[string]string{"litchi.project": "acme"},
		}, snapRef)
		if err != nil {
			t.Fatalf("CreateFromSnapshot failed: %v", err)
		}
		if ref.ID != "litchi-env-1" || ref.Name != "litchi-env-1" {
			t.Fatalf("unexpected InstanceRef: %+v", ref)
		}
		if len(srv.createdReqs) != 1 {
			t.Fatalf("got %d CreateInstance calls, want 1", len(srv.createdReqs))
		}
		req := srv.createdReqs[0]
		if req.Devices["root"]["size"] != "30GiB" {
			t.Fatalf("root size = %q, want 30GiB", req.Devices["root"]["size"])
		}
		if req.Config[managedConfigKey] != "true" {
			t.Fatalf("expected %s=true, got %+v", managedConfigKey, req.Config)
		}
		if req.Config[envIDConfigKey] != "env-uuid-123" {
			t.Fatalf("expected %s=env-uuid-123, got %+v", envIDConfigKey, req.Config)
		}
		if req.Config["user.litchi.project"] != "acme" {
			t.Fatalf("expected user.litchi.project=acme, got %+v", req.Config)
		}
	})

	t.Run("40GiB request against 30GiB snapshot grows to 40GiB", func(t *testing.T) {
		srv := newServer()
		drv := &Driver{client: srv}

		_, err := drv.CreateFromSnapshot(context.Background(), sandbox.CreateSpec{
			Name:        "litchi-env-2",
			RuntimeType: sandbox.RuntimeVM,
			Profile:     "litchi-isolated",
			DiskGB:      40,
		}, snapRef)
		if err != nil {
			t.Fatalf("CreateFromSnapshot failed: %v", err)
		}
		if got := srv.createdReqs[0].Devices["root"]["size"]; got != "40GiB" {
			t.Fatalf("root size = %q, want 40GiB", got)
		}
	})

	t.Run("0 request with no source or profile size omits root device override", func(t *testing.T) {
		srv := &fakeInstanceServer{
			instances: map[string]*api.Instance{
				"tpl-unsized": {Name: "tpl-unsized", InstancePut: api.InstancePut{Profiles: []string{"default"}}},
			},
			profiles: map[string]*api.Profile{
				"default": {Name: "default", ProfilePut: api.ProfilePut{Devices: api.DevicesMap{"root": {"type": "disk", "path": "/", "pool": "default"}}}},
			},
		}
		drv := &Driver{client: srv}
		_, err := drv.CreateFromSnapshot(context.Background(), sandbox.CreateSpec{
			Name:        "litchi-env-4",
			RuntimeType: sandbox.RuntimeVM,
			Profile:     "default",
		}, "tpl-unsized/snap-1")
		if err != nil {
			t.Fatalf("CreateFromSnapshot failed: %v", err)
		}
		if len(srv.createdReqs[0].Devices) != 0 {
			t.Fatalf("expected omitted devices, got %#v", srv.createdReqs[0].Devices)
		}
	})
}

func TestCapabilitiesInspectListManagedSnapshotsAndImageManager(t *testing.T) {
	srv := &fakeInstanceServer{
		instances: map[string]*api.Instance{
			"litchi-env-a": {
				Name:        "litchi-env-a",
				Status:      "Running",
				InstancePut: api.InstancePut{Config: api.ConfigMap{managedConfigKey: "true", envIDConfigKey: "env-a"}},
			},
			"litchi-env-b": {
				Name:        "litchi-env-b",
				Status:      "Stopped",
				InstancePut: api.InstancePut{Config: api.ConfigMap{managedConfigKey: "true", envIDConfigKey: "env-b"}},
			},
			"unrelated-vm": {
				Name:   "unrelated-vm",
				Status: "Running",
			},
		},
		aliases: map[string]*api.ImageAliasesEntry{
			"litchi-base-vm": {
				Name:                 "litchi-base-vm",
				ImageAliasesEntryPut: api.ImageAliasesEntryPut{Target: "fp-abc123"},
			},
		},
		images: map[string]*api.Image{
			"fp-abc123": {
				Fingerprint: "fp-abc123",
				ImagePut: api.ImagePut{
					Properties: map[string]string{
						"description": "Open Litchi base image (vm, Antigravity CLI)",
					},
				},
			},
		},
	}

	drv := &Driver{client: srv}
	caps := drv.Capabilities()
	if caps.Provider != "incus" || caps.ProviderKind != "self_hosted" || caps.ElasticCapacity || !caps.SupportsSnapshots || !caps.SupportsHibernate {
		t.Fatalf("unexpected capabilities: %+v", caps)
	}

	ctx := context.Background()

	// Inspect running vs missing
	st, err := drv.Inspect(ctx, sandbox.InstanceRef{ID: "litchi-env-a"})
	if err != nil || st.State != "running" || st.EnvID != "env-a" {
		t.Fatalf("Inspect(litchi-env-a) = (%+v, %v)", st, err)
	}
	missing, err := drv.Inspect(ctx, sandbox.InstanceRef{ID: "litchi-missing"})
	if err != nil || missing.State != "missing" {
		t.Fatalf("Inspect(missing) = (%+v, %v)", missing, err)
	}

	// ListManaged filters out unrelated instances and preserves EnvID
	managed, err := drv.ListManaged(ctx)
	if err != nil {
		t.Fatalf("ListManaged: %v", err)
	}
	if len(managed) != 2 || managed[0].Ref.Name != "litchi-env-a" || managed[0].EnvID != "env-a" || managed[1].State != "stopped" {
		t.Fatalf("unexpected ListManaged: %+v", managed)
	}

	// CreateSnapshot & DeleteSnapshot
	snapRef, err := drv.CreateSnapshot(ctx, sandbox.InstanceRef{ID: "litchi-env-b"}, "snap-01")
	if err != nil || snapRef.Ref != "litchi-env-b/snap-01" || snapRef.SizeBytes != 1024 {
		t.Fatalf("CreateSnapshot = (%+v, %v)", snapRef, err)
	}
	if err := drv.DeleteSnapshot(ctx, snapRef.Ref); err != nil {
		t.Fatalf("DeleteSnapshot: %v", err)
	}
	if len(srv.deletedSnap) != 1 || srv.deletedSnap[0] != "litchi-env-b/snap-01" {
		t.Fatalf("deletedSnap = %+v", srv.deletedSnap)
	}

	// ImageManager.CheckBaseImage via SDK
	ready, info, err := drv.CheckBaseImage(ctx, "litchi-base-vm")
	if err != nil || !ready || !strings.Contains(info, "Antigravity") {
		t.Fatalf("CheckBaseImage = (ready=%v, info=%q, err=%v)", ready, info, err)
	}
	notReady, _, err := drv.CheckBaseImage(ctx, "nonexistent-alias")
	if err != nil || notReady {
		t.Fatalf("CheckBaseImage(nonexistent) = (ready=%v, err=%v)", notReady, err)
	}

	// ImageManager.ImportBaseImage via fake incus CLI
	tmp := t.TempDir()
	importedMarker := filepath.Join(tmp, "imported")
	fakeIncus := filepath.Join(tmp, "fake-incus")
	script := "#!/bin/sh\nif [ \"$1\" = \"image\" ] && [ \"$2\" = \"import\" ]; then\n  printf '%s %s\\n' \"$3\" \"$5\" > " + importedMarker + "\n  exit 0\nfi\nexit 0\n"
	if err := os.WriteFile(fakeIncus, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	drv.SetIncusBin(fakeIncus)
	if err := drv.ImportBaseImage(ctx, "/tmp/test.tar.zst", "litchi-base-vm"); err != nil {
		t.Fatalf("ImportBaseImage: %v", err)
	}
	rawMarker, err := os.ReadFile(importedMarker)
	if err != nil || !strings.Contains(string(rawMarker), "/tmp/test.tar.zst litchi-base-vm") {
		t.Fatalf("unexpected import marker: %q err=%v", string(rawMarker), err)
	}
}
