package provider

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/todoroff/terraform-provider-multipass/internal/models"
	"github.com/todoroff/terraform-provider-multipass/internal/multipasscli"
)

type auditMountClient struct {
	*testClient
	calls      []string
	attached   map[string]string
	failAfter  string
	replyDelay time.Duration
	disabled   bool
	settingErr error
}

func (c *auditMountClient) MountsEnabled(context.Context) (bool, error) {
	return !c.disabled, c.settingErr
}

func newMountUpdateClient(attached map[string]string) *auditMountClient {
	client := newResizeFixture().client
	client.getInstance = func(_ context.Context, name string) (*models.Instance, error) {
		vm := &models.Instance{Name: name, State: "Running"}
		for target, source := range attached {
			vm.Mounts = append(vm.Mounts, models.Mount{HostPath: source, InstancePath: target})
		}
		return vm, nil
	}
	return &auditMountClient{testClient: client, attached: attached}
}

func (c *auditMountClient) Unmount(_ context.Context, instance string, mount models.Mount) error {
	c.calls = append(c.calls, "unmount "+instance+":"+mount.InstancePath)
	if _, ok := c.attached[mount.InstancePath]; !ok {
		return errors.New("path is not mounted")
	}
	delete(c.attached, mount.InstancePath)
	if c.failAfter == "unmount" {
		time.Sleep(c.replyDelay)
		return multipasscli.ErrTimeout
	}
	return nil
}

func (c *auditMountClient) Mount(_ context.Context, instance string, mount models.Mount) error {
	c.calls = append(c.calls, "mount "+mount.HostPath+" "+instance+":"+mount.InstancePath)
	if mount.HostPath == "/missing-new-host-data" {
		return errors.New("new host path unavailable")
	}
	if c.attached != nil {
		if _, ok := c.attached[mount.InstancePath]; ok {
			return errors.New("path is already mounted")
		}
		c.attached[mount.InstancePath] = mount.HostPath
	}
	if c.failAfter == "mount" {
		time.Sleep(c.replyDelay)
		return multipasscli.ErrTimeout
	}
	return nil
}

func mountValue(typ tftypes.Type, host, target string) tftypes.Value {
	return tftypes.NewValue(typ, map[string]tftypes.Value{
		"host_path":     tftypes.NewValue(tftypes.String, host),
		"instance_path": tftypes.NewValue(tftypes.String, target),
		"read_only":     tftypes.NewValue(tftypes.Bool, false),
	})
}

func TestRecoveredLaunchReconcilesMounts(t *testing.T) {
	dir, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name        string
		source      string
		existing    string
		infoErr     error
		wantCalls   []string
		wantManaged int
		wantError   bool
	}{
		{name: "missing", source: "/data", wantCalls: []string{"mount /data vm:/work"}, wantManaged: 2},
		{name: "already present", source: "/data", existing: "/data", wantManaged: 2},
		{name: "conflicting target", source: "/data", existing: "/manual", wantManaged: 1, wantError: true},
		{name: "mount failure", source: "/missing-new-host-data", wantCalls: []string{"mount /missing-new-host-data vm:/work"}, wantManaged: 1, wantError: true},
		{name: "cannot inspect", source: "/data", infoErr: errors.New("info failed"), wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			launched := false
			c := &auditMountClient{testClient: &testClient{
				launchInstance: func(context.Context, models.LaunchOptions) error {
					launched = true
					return multipasscli.ErrTimeout
				},
				listInstances: func(context.Context, bool) ([]models.Instance, error) {
					if !launched {
						return nil, nil
					}
					return []models.Instance{{Name: "vm", State: "Running"}}, nil
				},
				getInstance: func(context.Context, string) (*models.Instance, error) {
					mounts := []models.Mount{{HostPath: dir, InstancePath: "/home/ubuntu/project"}, {HostPath: "/home", InstancePath: "/home/ubuntu/Home"}}
					if tc.existing != "" {
						mounts = append(mounts, models.Mount{HostPath: tc.existing, InstancePath: "/work"})
					}
					return &models.Instance{Name: "vm", State: "Running", Mounts: mounts}, tc.infoErr
				},
			}}
			r := &instanceResource{client: c, commandTimeout: time.Second, versions: zoneVersions}
			ctx := context.Background()
			s := resourceSchema(r)
			typ := s.Type().TerraformType(ctx).(tftypes.Object).AttributeTypes["mounts"].(tftypes.List).ElementType
			values := map[string]any{
				"name": "vm", "networks": []tftypes.Value{},
				"mounts": []tftypes.Value{mountValue(typ, ".", "project"), mountValue(typ, tc.source, "/work")},
			}
			resp := resource.CreateResponse{State: tfsdk.State{Schema: s}}
			r.Create(ctx, resource.CreateRequest{Plan: tfsdk.Plan{Schema: s, Raw: resourceValue(s, values)}}, &resp)
			var got instanceResourceModel
			if d := resp.State.Get(ctx, &got); d.HasError() {
				t.Fatal(d)
			}
			if resp.Diagnostics.HasError() != tc.wantError || !reflect.DeepEqual(c.calls, tc.wantCalls) ||
				got.ID.ValueString() != "vm" || len(got.Mounts) != tc.wantManaged {
				t.Fatalf("calls=%v state=%+v diagnostics=%v", c.calls, got, resp.Diagnostics)
			}
		})
	}
}

func TestMountUpdateOnlyTouchesChangedTargets(t *testing.T) {
	ctx := context.Background()
	c := newMountUpdateClient(map[string]string{"/old-target": "/old", "/keep": "/keep"})
	r := &instanceResource{client: c, commandTimeout: time.Second}
	s := resourceSchema(r)
	typ := s.Type().TerraformType(ctx).(tftypes.Object).AttributeTypes["mounts"].(tftypes.List).ElementType
	keep := mountValue(typ, "/keep", "/keep")
	values := resizeValues()
	values["mounts"] = []tftypes.Value{keep, mountValue(typ, "/old", "/old-target")}
	state := tfsdk.State{Schema: s, Raw: resourceValue(s, values)}
	values["mounts"] = []tftypes.Value{mountValue(typ, "/new", "/new-target"), keep}
	resp := resource.UpdateResponse{State: state}
	r.Update(ctx, resource.UpdateRequest{State: state, Plan: tfsdk.Plan{Schema: s, Raw: resourceValue(s, values)}}, &resp)
	if resp.Diagnostics.HasError() || !reflect.DeepEqual(c.calls, []string{"unmount vm:/old-target", "mount /new vm:/new-target"}) {
		t.Fatalf("calls=%v diagnostics=%v", c.calls, resp.Diagnostics)
	}
}

func TestMountUpdateRestoresMissingManagedTargets(t *testing.T) {
	for _, tc := range []struct {
		name, source, live string
		wantError          bool
		wantManaged        int
		wantSource         string
		wantCalls          []string
	}{
		{"missing", "/keep", "", false, 2, "/keep", []string{"mount /keep vm:/keep", "mount /new vm:/new"}},
		{"cannot restore", "/missing-new-host-data", "", true, 0, "", []string{"mount /missing-new-host-data vm:/keep"}},
		{"occupied", "/keep", "/manual", true, 1, "/manual", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			c := newMountUpdateClient(map[string]string{"/extra": "/other"})
			if tc.live != "" {
				c.attached["/keep"] = tc.live
			}
			r := &instanceResource{client: c, commandTimeout: time.Second}
			s := resourceSchema(r)
			typ := s.Type().TerraformType(ctx).(tftypes.Object).AttributeTypes["mounts"].(tftypes.List).ElementType
			values := resizeValues()
			keep := mountValue(typ, tc.source, "/keep")
			values["mounts"] = []tftypes.Value{keep}
			state := tfsdk.State{Schema: s, Raw: resourceValue(s, values)}
			values["mounts"] = []tftypes.Value{keep, mountValue(typ, "/new", "/new")}
			resp := resource.UpdateResponse{State: state}
			r.Update(ctx, resource.UpdateRequest{State: state, Plan: tfsdk.Plan{Schema: s, Raw: resourceValue(s, values)}}, &resp)
			var got instanceResourceModel
			if resp.Diagnostics.HasError() != tc.wantError || !reflect.DeepEqual(c.calls, tc.wantCalls) ||
				c.attached["/extra"] != "/other" || resp.State.Get(ctx, &got).HasError() {
				t.Fatalf("calls=%v attached=%v diagnostics=%v", c.calls, c.attached, resp.Diagnostics)
			}
			if len(got.Mounts) != tc.wantManaged || c.attached["/keep"] != tc.wantSource {
				t.Fatalf("wrong state: mounts=%v attached=%v", got.Mounts, c.attached)
			}
		})
	}
}

func TestRelativeUnmountUsesDaemonTarget(t *testing.T) {
	for _, tc := range []struct{ daemon, configured, target string }{
		{"1.16.1", "project", "project"},
		{"1.17.0", "project", "/home/ubuntu/project"},
		// A persisted mount created before upgrading the daemon retains its relative key.
		{"1.17.0", "project", "project"},
		{"1.16.1+win", "work\\src", "work/src"},
		{"1.17.0+win", "work\\src", "/home/ubuntu/work/src"},
	} {
		t.Run(tc.daemon+"/"+tc.target, func(t *testing.T) {
			ctx := context.Background()
			c := newMountUpdateClient(map[string]string{tc.target: "/host"})
			r := &instanceResource{client: c, commandTimeout: time.Second, versions: models.VersionInfo{Client: "1.17.0", Daemon: tc.daemon}}
			s := resourceSchema(r)
			typ := s.Type().TerraformType(ctx).(tftypes.Object).AttributeTypes["mounts"].(tftypes.List).ElementType
			values := resizeValues()
			values["mounts"] = []tftypes.Value{mountValue(typ, "/host", tc.configured)}
			state := tfsdk.State{Schema: s, Raw: resourceValue(s, values)}
			resp := resource.UpdateResponse{State: state}
			r.Update(ctx, resource.UpdateRequest{State: state, Plan: tfsdk.Plan{Schema: s, Raw: resourceValue(s, resizeValues())}}, &resp)
			if resp.Diagnostics.HasError() || !reflect.DeepEqual(c.calls, []string{"unmount vm:" + tc.target}) {
				t.Fatalf("calls=%v diagnostics=%v", c.calls, resp.Diagnostics)
			}
		})
	}
}

func TestRemoteMountTargetUsesDaemonSeparators(t *testing.T) {
	for _, tc := range []struct{ client, daemon, configured, want string }{
		{"1.17.0", "1.17.0+win", "work\\src", "/home/ubuntu/work/src"},
		{"1.17.0", "1.17.0+win", "\\work\\src", "/work/src"},
		{"1.17.0+win", "1.17.0", "work\\src", "/home/ubuntu/work\\src"},
	} {
		r := &instanceResource{customServer: true, versions: models.VersionInfo{Client: tc.client, Daemon: tc.daemon}}
		if got := r.mountTarget(tc.configured); got != tc.want {
			t.Errorf("daemon %s target %q: got %q, want %q", tc.daemon, tc.configured, got, tc.want)
		}
	}
}

func TestMountUpdateRequiresVersionForAmbiguousTargets(t *testing.T) {
	for _, tc := range []struct {
		name, version, configured, reported, retryVersion string
		remote                                            bool
	}{
		{"missing daemon version", "", "project", "/home/ubuntu/project", "1.17.0", false},
		{"invalid daemon version", "unknown", "project", "/home/ubuntu/project", "1.17.0", false},
		{"legacy relative key", "", "/home/ubuntu/project", "project", "1.17.0", false},
		{"remote Windows separators", "", "/work\\src", "/work/src", "1.17.0+win", true},
		{"remote Windows parent", "unknown", "/work\\src/../dst", "/work/dst", "1.17.0+win", true},
		{"remote POSIX backslash", "", "/work\\src", "/work\\src", "1.17.0", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			c := newMountUpdateClient(map[string]string{tc.reported: "/host"})
			r := &instanceResource{client: c, commandTimeout: time.Second, customServer: tc.remote, versions: models.VersionInfo{Client: "1.17.0", Daemon: tc.version}}
			s := resourceSchema(r)
			typ := s.Type().TerraformType(ctx).(tftypes.Object).AttributeTypes["mounts"].(tftypes.List).ElementType
			values := resizeValues()
			values["mounts"] = []tftypes.Value{mountValue(typ, "/host", tc.configured)}
			state := tfsdk.State{Schema: s, Raw: resourceValue(s, values)}
			plan := tfsdk.Plan{Schema: s, Raw: resourceValue(s, resizeValues())}
			resp := resource.UpdateResponse{State: state}
			r.Update(ctx, resource.UpdateRequest{State: state, Plan: plan}, &resp)
			if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics.Errors()[0].Detail(), "daemon version") ||
				len(c.calls) != 0 || !resp.State.Raw.Equal(state.Raw) {
				t.Fatalf("lost mount with unknown version: %v, %v, %s", c.calls, resp.Diagnostics, resp.State.Raw)
			}
			r.versions.Daemon = tc.retryVersion
			retry := resource.UpdateResponse{State: resp.State}
			r.Update(ctx, resource.UpdateRequest{State: resp.State, Plan: plan}, &retry)
			if retry.Diagnostics.HasError() || !reflect.DeepEqual(c.calls, []string{"unmount vm:" + tc.reported}) {
				t.Fatalf("retry: %v, %v", c.calls, retry.Diagnostics)
			}
		})
	}
}

func TestUnrelatedRelativeMountDoesNotRequireDaemonVersion(t *testing.T) {
	ctx := context.Background()
	c := newMountUpdateClient(map[string]string{"project": "/manual", "/data": "/host"})
	r := &instanceResource{client: c}
	state := instanceResourceModel{Name: types.StringValue("vm"), Mounts: []mountConfigModel{
		{HostPath: types.StringValue("/host"), InstancePath: types.StringValue("/data")},
	}}
	if err := r.applyMountChanges(ctx, ctx, &state, nil); err != nil || !reflect.DeepEqual(c.calls, []string{"unmount vm:/data"}) {
		t.Fatalf("unrelated relative target blocked removal: %v, %v", c.calls, err)
	}
}

func TestEmptyMountReportRequiresEnabledMounts(t *testing.T) {
	for _, tc := range []struct {
		name     string
		disabled bool
		err      error
	}{
		{"disabled", true, nil},
		{"unreadable", false, errors.New("setting unavailable")},
		{"confirmed absent", false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			c := newMountUpdateClient(map[string]string{})
			c.disabled, c.settingErr = tc.disabled, tc.err
			r := &instanceResource{client: c, commandTimeout: time.Second}
			s := resourceSchema(r)
			typ := s.Type().TerraformType(ctx).(tftypes.Object).AttributeTypes["mounts"].(tftypes.List).ElementType
			values := resizeValues()
			values["mounts"] = []tftypes.Value{mountValue(typ, "/host", "/data")}
			state := tfsdk.State{Schema: s, Raw: resourceValue(s, values)}
			plan := tfsdk.Plan{Schema: s, Raw: resourceValue(s, resizeValues())}
			resp := resource.UpdateResponse{State: state}
			r.Update(ctx, resource.UpdateRequest{State: state, Plan: plan}, &resp)
			blocked := tc.disabled || tc.err != nil
			var got instanceResourceModel
			if resp.Diagnostics.HasError() != blocked || len(c.calls) != 0 || resp.State.Get(ctx, &got).HasError() ||
				(blocked && !resp.State.Raw.Equal(state.Raw)) || (!blocked && len(got.Mounts) != 0) {
				t.Fatalf("calls=%v mounts=%v diagnostics=%v", c.calls, got.Mounts, resp.Diagnostics)
			}
			if blocked {
				// Once the setting is readable and enabled the original mount reappears.
				c.disabled, c.settingErr = false, nil
				c.attached["/data"] = "/host"
				retry := resource.UpdateResponse{State: resp.State}
				r.Update(ctx, resource.UpdateRequest{State: resp.State, Plan: plan}, &retry)
				if retry.Diagnostics.HasError() || !reflect.DeepEqual(c.calls, []string{"unmount vm:/data"}) {
					t.Fatalf("retry calls=%v diagnostics=%v", c.calls, retry.Diagnostics)
				}
			}
		})
	}
}

func TestRemoteMountSourceIsCaseSensitive(t *testing.T) {
	ctx := context.Background()
	c := newMountUpdateClient(map[string]string{"/work": "/srv/App"})
	r := &instanceResource{client: c, customServer: true}
	state := instanceResourceModel{Name: types.StringValue("vm")}
	config := []mountConfigModel{{
		HostPath: types.StringValue("/srv/app"), InstancePath: types.StringValue("/work"),
	}}
	if err := r.applyMountChanges(ctx, ctx, &state, config); err == nil || len(state.Mounts) != 0 {
		t.Fatalf("adopted a different remote source: %v, %v", state.Mounts, err)
	}
	state.Mounts = config
	if err := r.applyMountChanges(ctx, ctx, &state, nil); err == nil || len(state.Mounts) != 1 || len(c.calls) != 0 {
		t.Fatalf("removed a different remote source: %v, %v", c.calls, err)
	}
	c.attached["/work"] = "/srv/app"
	if err := r.applyMountChanges(ctx, ctx, &state, nil); err != nil || len(state.Mounts) != 0 ||
		!reflect.DeepEqual(c.calls, []string{"unmount vm:/work"}) {
		t.Fatalf("failed to remove the matching source: %v, %v", c.calls, err)
	}
}

func TestLocalMountSourceCaseUsesFilesystemIdentity(t *testing.T) {
	for _, tc := range []struct{ name, old, next string }{
		{"case only", "App", "app"},
		// Unicode case folding equates K and the Kelvin sign even on
		// filesystems that allow separate directories with these names.
		{"Unicode fold", "K", "\u212a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			old, next := filepath.Join(dir, tc.old), filepath.Join(dir, tc.next)
			if err := os.Mkdir(old, 0o700); err != nil {
				t.Fatal(err)
			}
			wantSource := next
			wantCalls := []string{"unmount vm:/work", "mount " + next + " vm:/work"}
			if err := os.Mkdir(next, 0o700); os.IsExist(err) {
				// Both spellings refer to the same directory on this volume.
				wantSource, wantCalls = old, nil
			} else if err != nil {
				t.Fatal(err)
			}

			ctx := context.Background()
			c := newMountUpdateClient(map[string]string{"/work": old})
			r := &instanceResource{client: c}
			mount := mountConfigModel{HostPath: types.StringValue(old), InstancePath: types.StringValue("/work")}
			state := instanceResourceModel{Name: types.StringValue("vm"), Mounts: []mountConfigModel{mount}}
			mount.HostPath = types.StringValue(next)
			if err := r.applyMountChanges(ctx, ctx, &state, []mountConfigModel{mount}); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(c.calls, wantCalls) || c.attached["/work"] != wantSource || len(state.Mounts) != 1 || state.Mounts[0] != mount {
				t.Fatalf("calls=%v attached=%v state=%v", c.calls, c.attached, state.Mounts)
			}
		})
	}
}

func TestMountSourceSymlink(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "source")
	if err := os.Mkdir(source, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(source, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	reported, err := filepath.EvalSymlinks(source)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	c := newMountUpdateClient(map[string]string{"/project": reported})
	r := &instanceResource{client: c, commandTimeout: time.Second}
	s := resourceSchema(r)
	typ := s.Type().TerraformType(ctx).(tftypes.Object).AttributeTypes["mounts"].(tftypes.List).ElementType
	values := resizeValues()
	values["mounts"] = []tftypes.Value{mountValue(typ, link, "/project")}
	state := tfsdk.State{Schema: s, Raw: resourceValue(s, values)}
	var model instanceResourceModel
	if d := state.Get(ctx, &model); d.HasError() {
		t.Fatal(d)
	}
	remote := &instanceResource{customServer: true}
	if remote.sameMountSourceAndMode(models.Mount{HostPath: reported}, mountConfigToModel(model.Mounts[0])) {
		t.Fatal("local symlinks must not establish ownership on a remote daemon")
	}
	if err := r.recoverLaunchMounts(ctx, &model); err != nil || len(model.Mounts) != 1 || len(c.calls) != 0 {
		t.Fatalf("recovery rejected existing mount: %v %v", c.calls, err)
	}
	resp := resource.UpdateResponse{State: state}
	r.Update(ctx, resource.UpdateRequest{State: state, Plan: tfsdk.Plan{Schema: s, Raw: resourceValue(s, resizeValues())}}, &resp)
	if resp.Diagnostics.HasError() || !reflect.DeepEqual(c.calls, []string{"unmount vm:/project"}) {
		t.Fatalf("calls=%v diagnostics=%v", c.calls, resp.Diagnostics)
	}
}

func TestFailedMountUpdateCanBeReverted(t *testing.T) {
	ctx := context.Background()
	c := newMountUpdateClient(map[string]string{"/data": "/old-host-data", "/keep": "/keep"})
	r := &instanceResource{client: c, commandTimeout: time.Second}
	s := resourceSchema(r)
	typ := s.Type().TerraformType(ctx).(tftypes.Object).AttributeTypes["mounts"].(tftypes.List).ElementType
	mount := func(host string) []tftypes.Value {
		return []tftypes.Value{mountValue(typ, host, "/data"), mountValue(typ, "/keep", "/keep")}
	}
	values := resizeValues()
	values["mounts"] = mount("/old-host-data")
	state := tfsdk.State{Schema: s, Raw: resourceValue(s, values)}
	values["mounts"] = mount("/missing-new-host-data")
	resp := resource.UpdateResponse{State: state}
	r.Update(ctx, resource.UpdateRequest{State: state, Plan: tfsdk.Plan{Schema: s, Raw: resourceValue(s, values)}}, &resp)
	if !resp.Diagnostics.HasError() {
		t.Fatal("expected failed mount")
	}
	read := resource.ReadResponse{State: resp.State}
	r.Read(ctx, resource.ReadRequest{State: resp.State}, &read)
	if read.Diagnostics.HasError() {
		t.Fatal(read.Diagnostics)
	}
	values["mounts"] = mount("/old-host-data")
	retry := resource.UpdateResponse{State: read.State}
	r.Update(ctx, resource.UpdateRequest{State: read.State, Plan: tfsdk.Plan{Schema: s, Raw: resourceValue(s, values)}}, &retry)
	if retry.Diagnostics.HasError() {
		t.Fatal(retry.Diagnostics)
	}
	if !reflect.DeepEqual(c.calls, []string{"unmount vm:/data", "mount /missing-new-host-data vm:/data", "mount /old-host-data vm:/data"}) {
		t.Fatal(c.calls)
	}
	t.Logf("reverting to original config restores the mount; all calls=%v", c.calls)
}

func TestFailedMountUpdateKeepsEquivalentTarget(t *testing.T) {
	ctx := context.Background()
	c := newMountUpdateClient(map[string]string{"/data": "/src"})
	r := &instanceResource{client: c, commandTimeout: time.Second}
	s := resourceSchema(r)
	typ := s.Type().TerraformType(ctx).(tftypes.Object).AttributeTypes["mounts"].(tftypes.List).ElementType
	values := resizeValues()
	values["mounts"] = []tftypes.Value{mountValue(typ, "/src", "/data")}
	state := tfsdk.State{Schema: s, Raw: resourceValue(s, values)}
	values["mounts"] = []tftypes.Value{mountValue(typ, "/missing-new-host-data", "/other"), mountValue(typ, "/src", "/data/")}
	failed := resource.UpdateResponse{State: state}
	r.Update(ctx, resource.UpdateRequest{State: state, Plan: tfsdk.Plan{Schema: s, Raw: resourceValue(s, values)}}, &failed)
	if !failed.Diagnostics.HasError() || !reflect.DeepEqual(c.calls, []string{"mount /missing-new-host-data vm:/other"}) {
		t.Fatalf("calls=%v diagnostics=%v", c.calls, failed.Diagnostics)
	}

	read := resource.ReadResponse{State: failed.State}
	r.Read(ctx, resource.ReadRequest{State: failed.State}, &read)
	var got instanceResourceModel
	if read.Diagnostics.HasError() || read.State.Get(ctx, &got).HasError() || len(got.Mounts) != 1 ||
		got.Mounts[0].HostPath.ValueString() != "/src" || r.mountTarget(got.Mounts[0].InstancePath.ValueString()) != "/data" {
		t.Fatalf("lost retained mount: state=%v attached=%v diagnostics=%v", got.Mounts, c.attached, read.Diagnostics)
	}
	remove := resource.UpdateResponse{State: read.State}
	r.Update(ctx, resource.UpdateRequest{State: read.State, Plan: tfsdk.Plan{Schema: s, Raw: resourceValue(s, resizeValues())}}, &remove)
	if remove.Diagnostics.HasError() || len(c.attached) != 0 || !reflect.DeepEqual(c.calls, []string{"mount /missing-new-host-data vm:/other", "unmount vm:/data"}) {
		t.Fatalf("calls=%v attached=%v diagnostics=%v", c.calls, c.attached, remove.Diagnostics)
	}
}

func TestMountUpdateRetriesAfterLostReply(t *testing.T) {
	for _, step := range []string{"unmount", "mount"} {
		t.Run(step, func(t *testing.T) {
			ctx := context.Background()
			c := newMountUpdateClient(map[string]string{"/data": "/old", "/manual": "/other"})
			c.failAfter = step
			r := &instanceResource{client: c, commandTimeout: time.Second}
			s := resourceSchema(r)
			typ := s.Type().TerraformType(ctx).(tftypes.Object).AttributeTypes["mounts"].(tftypes.List).ElementType
			values := resizeValues()
			values["mounts"] = []tftypes.Value{mountValue(typ, "/old", "/data")}
			state := tfsdk.State{Schema: s, Raw: resourceValue(s, values)}
			values["mounts"] = []tftypes.Value{mountValue(typ, "/new", "/data")}
			plan := tfsdk.Plan{Schema: s, Raw: resourceValue(s, values)}
			first := resource.UpdateResponse{State: state}
			r.Update(ctx, resource.UpdateRequest{State: state, Plan: plan}, &first)
			if !first.Diagnostics.HasError() {
				t.Fatal("expected timeout")
			}
			c.failAfter = ""
			read := resource.ReadResponse{State: first.State}
			r.Read(ctx, resource.ReadRequest{State: first.State}, &read)
			if read.Diagnostics.HasError() {
				t.Fatal(read.Diagnostics)
			}
			retry := resource.UpdateResponse{State: read.State}
			r.Update(ctx, resource.UpdateRequest{State: read.State, Plan: plan}, &retry)
			var got instanceResourceModel
			if retry.Diagnostics.HasError() || retry.State.Get(ctx, &got).HasError() ||
				len(got.Mounts) != 1 || got.Mounts[0].HostPath.ValueString() != "/new" ||
				!reflect.DeepEqual(c.attached, map[string]string{"/data": "/new", "/manual": "/other"}) ||
				!reflect.DeepEqual(c.calls, []string{"unmount vm:/data", "mount /new vm:/data"}) {
				t.Fatalf("calls=%v attached=%v state=%v diagnostics=%v", c.calls, c.attached, got.Mounts, retry.Diagnostics)
			}
		})
	}
}

func TestMountUpdateRollbackAfterTimeout(t *testing.T) {
	for _, step := range []string{"mount", "unmount"} {
		t.Run(step, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				c := newMountUpdateClient(map[string]string{"/data": "/old", "/manual": "/other"})
				c.failAfter, c.replyDelay = step, 2*time.Second
				get := c.getInstance
				recoveryRead := false
				c.getInstance = func(ctx context.Context, name string) (*models.Instance, error) {
					// A successful unmount has its own verification before the
					// replacement mount. Check the read after the failed command.
					if !recoveryRead && len(c.calls) > 0 && strings.HasPrefix(c.calls[len(c.calls)-1], step+" ") {
						recoveryRead = true
						deadline, ok := ctx.Deadline()
						if !ok || ctx.Err() != nil || time.Until(deadline) > 30*time.Second {
							t.Fatalf("invalid recovery context: %v, %v", ctx.Err(), deadline)
						}
					}
					return get(ctx, name)
				}
				r := &instanceResource{client: c, commandTimeout: time.Second}
				s := resourceSchema(r)
				typ := s.Type().TerraformType(ctx).(tftypes.Object).AttributeTypes["mounts"].(tftypes.List).ElementType
				values := resizeValues()
				values["mounts"] = []tftypes.Value{mountValue(typ, "/old", "/data")}
				state := tfsdk.State{Schema: s, Raw: resourceValue(s, values)}
				values["mounts"] = []tftypes.Value{mountValue(typ, "/new", "/data")}
				failed := resource.UpdateResponse{State: state}
				r.Update(ctx, resource.UpdateRequest{State: state, Plan: tfsdk.Plan{Schema: s, Raw: resourceValue(s, values)}}, &failed)
				if !failed.Diagnostics.HasError() || !strings.Contains(failed.Diagnostics.Errors()[0].Detail(), multipasscli.ErrTimeout.Error()) {
					t.Fatalf("lost original error: %v", failed.Diagnostics)
				}
				if !recoveryRead {
					t.Fatal("missing recovery read after timeout")
				}
				var partial instanceResourceModel
				if d := failed.State.Get(ctx, &partial); d.HasError() {
					t.Fatal(d)
				}
				if step == "unmount" && len(partial.Mounts) != 0 ||
					step == "mount" && (len(partial.Mounts) != 1 || partial.Mounts[0].HostPath.ValueString() != "/new") {
					t.Fatalf("state after lost %s reply: %v", step, partial.Mounts)
				}
				c.failAfter = ""
				read := resource.ReadResponse{State: failed.State}
				r.Read(ctx, resource.ReadRequest{State: failed.State}, &read)
				rollback := resource.UpdateResponse{State: read.State}
				r.Update(ctx, resource.UpdateRequest{State: read.State, Plan: tfsdk.Plan{Schema: s, Raw: state.Raw}}, &rollback)
				if read.Diagnostics.HasError() || rollback.Diagnostics.HasError() ||
					!reflect.DeepEqual(c.attached, map[string]string{"/data": "/old", "/manual": "/other"}) {
					t.Fatalf("rollback: calls=%v attached=%v diagnostics=%v %v", c.calls, c.attached, read.Diagnostics, rollback.Diagnostics)
				}
			})
		})
	}
}

func TestMountFailureOnlyRecordsConfirmedChanges(t *testing.T) {
	c := newMountUpdateClient(map[string]string{"/data": "/manual"})
	r := &instanceResource{client: c}
	ctx := context.Background()
	model := instanceResourceModel{Name: types.StringValue("vm")}
	addition := mountConfigModel{HostPath: types.StringValue("/new"), InstancePath: types.StringValue("/data")}
	if err := r.reconcileMountFailure(ctx, &model, &addition, multipasscli.ErrTimeout); !errors.Is(err, multipasscli.ErrTimeout) || len(model.Mounts) != 0 {
		t.Fatalf("adopted a conflicting source: %v %v", model.Mounts, err)
	}
	model.Mounts = []mountConfigModel{addition}
	c.getInstance = func(context.Context, string) (*models.Instance, error) {
		return nil, errors.New("info unavailable")
	}
	err := r.reconcileMountFailure(ctx, &model, nil, multipasscli.ErrTimeout)
	if !errors.Is(err, multipasscli.ErrTimeout) || !strings.Contains(err.Error(), "info unavailable") || len(model.Mounts) != 1 {
		t.Fatalf("lost ownership or original error after failed verification: %v %v", model.Mounts, err)
	}
	c.getInstance = func(context.Context, string) (*models.Instance, error) {
		t.Fatal("unexpected verification after cancellation or failure to start")
		return nil, nil
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if r.reconcileMountFailure(cancelled, &model, nil, multipasscli.ErrTimeout) != multipasscli.ErrTimeout ||
		r.reconcileMountFailure(ctx, &model, nil, multipasscli.ErrNotStarted) != multipasscli.ErrNotStarted {
		t.Fatal("lost original error when verification was skipped")
	}
}

func TestMountUpdateProtectsConflictingSource(t *testing.T) {
	ctx := context.Background()
	c := newMountUpdateClient(map[string]string{"/home/ubuntu/data": "/manual"})
	r := &instanceResource{client: c, versions: zoneVersions, commandTimeout: time.Second}
	s := resourceSchema(r)
	typ := s.Type().TerraformType(ctx).(tftypes.Object).AttributeTypes["mounts"].(tftypes.List).ElementType
	values := resizeValues()
	values["mounts"] = []tftypes.Value{mountValue(typ, "/old", "data")}
	state := tfsdk.State{Schema: s, Raw: resourceValue(s, values)}
	resp := resource.UpdateResponse{State: state}
	r.Update(ctx, resource.UpdateRequest{State: state, Plan: tfsdk.Plan{Schema: s, Raw: resourceValue(s, resizeValues())}}, &resp)
	if !resp.Diagnostics.HasError() || len(c.calls) != 0 || !resp.State.Raw.Equal(state.Raw) {
		t.Fatalf("calls=%v diagnostics=%v", c.calls, resp.Diagnostics)
	}

	// If both steps of the replacement completed before the state was
	// saved, a retry may see the desired source in place of the old one.
	values["mounts"] = []tftypes.Value{mountValue(typ, "/manual", "data")}
	retry := resource.UpdateResponse{State: state}
	r.Update(ctx, resource.UpdateRequest{State: state, Plan: tfsdk.Plan{Schema: s, Raw: resourceValue(s, values)}}, &retry)
	var got instanceResourceModel
	if retry.Diagnostics.HasError() || len(c.calls) != 0 || retry.State.Get(ctx, &got).HasError() ||
		len(got.Mounts) != 1 || got.Mounts[0].HostPath.ValueString() != "/manual" {
		t.Fatalf("calls=%v state=%v diagnostics=%v", c.calls, got.Mounts, retry.Diagnostics)
	}
}

func TestEmptyMountPathsRejectedBeforeMutation(t *testing.T) {
	for _, tc := range []struct{ field, host, target string }{
		{"host_path", "", "/data"},
		{"instance_path", "/host", ""},
	} {
		t.Run(tc.field, func(t *testing.T) {
			ctx := context.Background()
			c := newMountUpdateClient(map[string]string{"/data": "/host"})
			launched := false
			c.launchInstance = func(context.Context, models.LaunchOptions) error {
				launched = true
				return nil
			}
			c.listInstances = func(context.Context, bool) ([]models.Instance, error) {
				return nil, nil
			}
			r := &instanceResource{client: c, commandTimeout: time.Second}
			s := resourceSchema(r)
			typ := s.Type().TerraformType(ctx).(tftypes.Object).AttributeTypes["mounts"].(tftypes.List).ElementType
			values := map[string]any{"name": "vm", "networks": []tftypes.Value{}, "mounts": []tftypes.Value{mountValue(typ, tc.host, tc.target)}}
			config := resourceValue(s, values)
			server := providerserver.NewProtocol6(New("test")())()
			v, err := server.ValidateResourceConfig(ctx, &tfprotov6.ValidateResourceConfigRequest{TypeName: "multipass_instance", Config: dynamicValue(t, config)})
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, d := range v.Diagnostics {
				found = found || d.Severity == tfprotov6.DiagnosticSeverityError
			}
			if !found {
				t.Error("configuration accepted empty path")
			}
			// A path may be unknown at validation and resolve to an empty string at apply.
			create := resource.CreateResponse{State: tfsdk.State{Schema: s}}
			r.Create(ctx, resource.CreateRequest{Plan: tfsdk.Plan{Schema: s, Raw: config}}, &create)
			if !create.Diagnostics.HasError() || launched {
				t.Errorf("launched=%t diagnostics=%v", launched, create.Diagnostics)
			}
			prior := resizeValues()
			prior["mounts"] = []tftypes.Value{mountValue(typ, "/host", "/data")}
			state := tfsdk.State{Schema: s, Raw: resourceValue(s, prior)}
			prior["mounts"] = values["mounts"]
			update := resource.UpdateResponse{State: state}
			r.Update(ctx, resource.UpdateRequest{State: state, Plan: tfsdk.Plan{Schema: s, Raw: resourceValue(s, prior)}}, &update)
			if !update.Diagnostics.HasError() || len(c.calls) != 0 || !update.State.Raw.Equal(state.Raw) {
				t.Fatalf("calls=%v diagnostics=%v", c.calls, update.Diagnostics)
			}
		})
	}
}

func TestDuplicateMountTargets(t *testing.T) {
	for _, tc := range []struct {
		name, daemon, first, second string
		duplicate                   bool
	}{
		{"same spelling", "1.16.1", "/data", "/data", true},
		{"trailing slash", "1.16.1", "/data", "/data/", true},
		{"clean path", "1.17.0", "/data", "/work/../data", true},
		{"Windows separators", "1.17.0+win", "work\\src", "/home/ubuntu/work/src", true},
		{"guest home", "1.17.0", "project", "/home/ubuntu/project", true},
		{"older daemon", "1.16.1", "project", "/home/ubuntu/project", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			c := newMountUpdateClient(map[string]string{tc.first: "/host"})
			c.launchInstance = func(context.Context, models.LaunchOptions) error {
				t.Fatal("launched with duplicate targets")
				return nil
			}
			c.listInstances = func(context.Context, bool) ([]models.Instance, error) {
				t.Fatal("contacted daemon before checking duplicate mount targets")
				return nil, nil
			}
			r := &instanceResource{client: c, commandTimeout: time.Second, versions: models.VersionInfo{Client: "1.17.0", Daemon: tc.daemon}}
			s := resourceSchema(r)
			typ := s.Type().TerraformType(ctx).(tftypes.Object).AttributeTypes["mounts"].(tftypes.List).ElementType
			first := mountValue(typ, "/host", tc.first)
			values := resizeValues()
			values["mounts"] = []tftypes.Value{first}
			state := tfsdk.State{Schema: s, Raw: resourceValue(s, values)}
			values["mounts"] = []tftypes.Value{first, mountValue(typ, "/host", tc.second)}
			plan := tfsdk.Plan{Schema: s, Raw: resourceValue(s, values)}
			check := resource.ModifyPlanResponse{}
			r.ModifyPlan(ctx, resource.ModifyPlanRequest{Plan: plan, Config: tfsdk.Config{Schema: s, Raw: plan.Raw}, State: state}, &check)
			if check.Diagnostics.HasError() != tc.duplicate {
				t.Fatalf("plan diagnostics=%v", check.Diagnostics)
			}
			if !tc.duplicate {
				return
			}
			create := resource.CreateResponse{State: tfsdk.State{Schema: s}}
			r.Create(ctx, resource.CreateRequest{Plan: plan}, &create)
			update := resource.UpdateResponse{State: state}
			r.Update(ctx, resource.UpdateRequest{State: state, Plan: plan}, &update)
			if !create.Diagnostics.HasError() || !update.Diagnostics.HasError() || len(c.calls) > 0 || !update.State.Raw.Equal(state.Raw) {
				t.Fatalf("calls=%v create=%v update=%v", c.calls, create.Diagnostics, update.Diagnostics)
			}
		})
	}
}

func TestMountPlanDefersUnknownTargets(t *testing.T) {
	ctx := context.Background()
	r := &instanceResource{versions: zoneVersions}
	s := resourceSchema(r)
	typ := s.Type().TerraformType(ctx).(tftypes.Object).AttributeTypes["mounts"].(tftypes.List).ElementType
	for _, mounts := range []any{tftypes.UnknownValue, []tftypes.Value{tftypes.NewValue(typ, tftypes.UnknownValue), mountValue(typ, "/host", "/data")}} {
		values := resizeValues()
		values["mounts"] = mounts
		raw := resourceValue(s, values)
		resp := resource.ModifyPlanResponse{}
		r.ModifyPlan(ctx, resource.ModifyPlanRequest{
			Plan: tfsdk.Plan{Schema: s, Raw: raw}, Config: tfsdk.Config{Schema: s, Raw: raw},
			State: tfsdk.State{Schema: s, Raw: tftypes.NewValue(raw.Type(), nil)},
		}, &resp)
		if resp.Diagnostics.HasError() {
			t.Fatal(resp.Diagnostics)
		}
	}
}

func TestRemovingDuplicateMountBlockKeepsDesiredTarget(t *testing.T) {
	ctx := context.Background()
	c := newMountUpdateClient(map[string]string{"/data": "/host"})
	r := &instanceResource{client: c, commandTimeout: time.Second}
	s := resourceSchema(r)
	typ := s.Type().TerraformType(ctx).(tftypes.Object).AttributeTypes["mounts"].(tftypes.List).ElementType
	values := resizeValues()
	keep := mountValue(typ, "/host", "/data")
	values["mounts"] = []tftypes.Value{keep, mountValue(typ, "/host", "/data/")}
	state := tfsdk.State{Schema: s, Raw: resourceValue(s, values)}
	values["mounts"] = []tftypes.Value{keep}
	resp := resource.UpdateResponse{State: state}
	r.Update(ctx, resource.UpdateRequest{State: state, Plan: tfsdk.Plan{Schema: s, Raw: resourceValue(s, values)}}, &resp)
	var got instanceResourceModel
	if resp.Diagnostics.HasError() || len(c.calls) != 0 || resp.State.Get(ctx, &got).HasError() || len(got.Mounts) != 1 {
		t.Fatalf("calls=%v mounts=%v diagnostics=%v", c.calls, got.Mounts, resp.Diagnostics)
	}
}

func TestMountUpdateRepairsLegacyTargetsWithDifferentSources(t *testing.T) {
	const absolute = "/home/ubuntu/project"
	for _, tc := range []struct {
		name, live, source string
		removeBoth, fail   bool
		wantCalls          []string
	}{
		{name: "restore retained source", live: "project", source: "/keep", wantCalls: []string{"unmount vm:project", "mount /keep vm:" + absolute}},
		{name: "retained source already attached", live: absolute, source: "/keep"},
		{name: "remove surviving second source", live: absolute, source: "/keep", removeBoth: true, wantCalls: []string{"unmount vm:" + absolute}},
		{name: "failed restoration", live: "project", source: "/missing-new-host-data", fail: true, wantCalls: []string{"unmount vm:project", "mount /missing-new-host-data vm:" + absolute}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			// These targets were distinct before Multipass 1.17. Only one survived.
			old := mountConfigModel{HostPath: types.StringValue("/old"), InstancePath: types.StringValue("project")}
			keep := mountConfigModel{HostPath: types.StringValue(tc.source), InstancePath: types.StringValue(absolute)}
			state := instanceResourceModel{Name: types.StringValue("vm"), Mounts: []mountConfigModel{old, keep}}
			desired := []mountConfigModel{keep}
			if tc.removeBoth {
				desired = nil
			}
			liveSource := "/old"
			if tc.live == absolute {
				liveSource = tc.source
			}
			c := newMountUpdateClient(map[string]string{tc.live: liveSource})
			r := &instanceResource{client: c, versions: zoneVersions}
			err := r.applyMountChanges(ctx, ctx, &state, desired)
			if (err != nil) != tc.fail || !reflect.DeepEqual(c.calls, tc.wantCalls) {
				t.Fatalf("calls=%v err=%v", c.calls, err)
			}
			if tc.fail || tc.removeBoth {
				if len(state.Mounts) != 0 || len(c.attached) != 0 {
					t.Fatalf("detached mount still recorded: %v, %v", state.Mounts, c.attached)
				}
			} else if !reflect.DeepEqual(state.Mounts, desired) || !reflect.DeepEqual(c.attached, map[string]string{absolute: tc.source}) {
				t.Fatalf("wrong retained mount: %v, %v", state.Mounts, c.attached)
			}
		})
	}
}

func TestMountUpdateRejectsAmbiguousDaemonTargets(t *testing.T) {
	ctx := context.Background()
	c := newMountUpdateClient(map[string]string{"project": "/host", "/home/ubuntu/project": "/host"})
	r := &instanceResource{client: c, versions: zoneVersions, commandTimeout: time.Second}
	s := resourceSchema(r)
	typ := s.Type().TerraformType(ctx).(tftypes.Object).AttributeTypes["mounts"].(tftypes.List).ElementType
	values := resizeValues()
	values["mounts"] = []tftypes.Value{mountValue(typ, "/host", "project")}
	state := tfsdk.State{Schema: s, Raw: resourceValue(s, values)}
	resp := resource.UpdateResponse{State: state}
	r.Update(ctx, resource.UpdateRequest{State: state, Plan: tfsdk.Plan{Schema: s, Raw: resourceValue(s, resizeValues())}}, &resp)
	if !resp.Diagnostics.HasError() || len(c.calls) != 0 || !resp.State.Raw.Equal(state.Raw) {
		t.Fatalf("calls=%v diagnostics=%v", c.calls, resp.Diagnostics)
	}
}

func TestMountUpdateScopesDaemonAmbiguityToManagedTargets(t *testing.T) {
	ctx := context.Background()
	c := newMountUpdateClient(map[string]string{
		"project": "/manual", "/home/ubuntu/project": "/other", "/data": "/old",
	})
	r := &instanceResource{client: c, versions: zoneVersions}
	state := instanceResourceModel{Name: types.StringValue("vm"), Mounts: []mountConfigModel{
		{HostPath: types.StringValue("/old"), InstancePath: types.StringValue("/data")},
	}}
	desired := []mountConfigModel{{HostPath: types.StringValue("/new"), InstancePath: types.StringValue("/data")}}
	if err := r.applyMountChanges(ctx, ctx, &state, desired); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(c.calls, []string{"unmount vm:/data", "mount /new vm:/data"}) ||
		c.attached["project"] != "/manual" || c.attached["/home/ubuntu/project"] != "/other" || c.attached["/data"] != "/new" {
		t.Fatalf("wrong mounts after update: %v, %v", c.calls, c.attached)
	}

	// A newly requested target matters even before it enters state.
	desired = append(desired, mountConfigModel{HostPath: types.StringValue("/manual"), InstancePath: types.StringValue("project")})
	if err := r.applyMountChanges(ctx, ctx, &state, desired); err == nil || !strings.Contains(err.Error(), "cannot distinguish") ||
		len(c.calls) != 2 || len(state.Mounts) != 1 {
		t.Fatalf("expected ambiguity for new target: %v, %v, %v", c.calls, state.Mounts, err)
	}
}
