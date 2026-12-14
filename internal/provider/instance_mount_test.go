package provider

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/todoroff/terraform-provider-multipass/internal/models"
	"github.com/todoroff/terraform-provider-multipass/internal/multipasscli"
)

type auditMountClient struct {
	multipasscli.Client
	calls []string
}

func (c *auditMountClient) Unmount(_ context.Context, instance string, mount models.Mount) error {
	c.calls = append(c.calls, "unmount "+instance+":"+mount.InstancePath)
	return nil
}

func (c *auditMountClient) Mount(_ context.Context, instance string, mount models.Mount) error {
	c.calls = append(c.calls, "mount "+mount.HostPath+" "+instance+":"+mount.InstancePath)
	if mount.HostPath == "/missing-new-host-data" {
		return errors.New("new host path unavailable")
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
			c := &auditMountClient{Client: &testClient{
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
	c := &auditMountClient{Client: newResizeFixture().client}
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

func TestRelativeUnmountUsesDaemonTarget(t *testing.T) {
	for _, tc := range []struct{ daemon, target string }{
		{"1.16.1", "project"},
		{"1.17.0", "/home/ubuntu/project"},
	} {
		t.Run(tc.daemon, func(t *testing.T) {
			ctx := context.Background()
			c := &auditMountClient{Client: newResizeFixture().client}
			r := &instanceResource{client: c, commandTimeout: time.Second, versions: models.VersionInfo{Client: "1.17.0", Daemon: tc.daemon}}
			s := resourceSchema(r)
			typ := s.Type().TerraformType(ctx).(tftypes.Object).AttributeTypes["mounts"].(tftypes.List).ElementType
			values := resizeValues()
			values["mounts"] = []tftypes.Value{mountValue(typ, "/host", "project")}
			state := tfsdk.State{Schema: s, Raw: resourceValue(s, values)}
			resp := resource.UpdateResponse{State: state}
			r.Update(ctx, resource.UpdateRequest{State: state, Plan: tfsdk.Plan{Schema: s, Raw: resourceValue(s, resizeValues())}}, &resp)
			if resp.Diagnostics.HasError() || !reflect.DeepEqual(c.calls, []string{"unmount vm:" + tc.target}) {
				t.Fatalf("calls=%v diagnostics=%v", c.calls, resp.Diagnostics)
			}
		})
	}
}

func TestFailedMountUpdateCanBeReverted(t *testing.T) {
	ctx := context.Background()
	f := newResizeFixture()
	c := &auditMountClient{Client: f.client}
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
