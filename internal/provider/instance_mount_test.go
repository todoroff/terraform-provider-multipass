package provider

import (
	"context"
	"errors"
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
