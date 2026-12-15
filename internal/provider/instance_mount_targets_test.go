package provider

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/todoroff/terraform-provider-multipass/internal/models"
)

func TestTildeMountTargets(t *testing.T) {
	for _, tc := range []struct{ daemon, raw, target string }{
		{"1.16.1", "~/project", "~/project"},
		{"1.17.0", "~/project", "/home/ubuntu/~/project"},
		{"1.17.1", "~/project", "/home/ubuntu/project"},
		{"1.17.1+win", "~//project", "/home/ubuntu/project"},
		{"1.17.1", "~user/project", "/home/ubuntu/~user/project"},
		{"1.17.1", "/srv/~/project", "/srv/~/project"},
	} {
		t.Run(tc.daemon+"/"+tc.raw, func(t *testing.T) {
			ctx := context.Background()
			c := newMountUpdateClient(map[string]string{tc.target: "/host"})
			r := &instanceResource{client: c, versions: models.VersionInfo{Client: "1.17.0", Daemon: tc.daemon}}
			if got := r.mountTarget(tc.raw); got != tc.target {
				t.Fatalf("got %q, want %q", got, tc.target)
			}
			mount := mountConfigModel{HostPath: types.StringValue("/host"), InstancePath: types.StringValue(tc.raw)}
			for _, other := range []string{"project", "/home/ubuntu/project"} {
				diags := r.validateMountTargets([]mountConfigModel{mount, {InstancePath: types.StringValue(other)}})
				if diags.HasError() != (tc.target == "/home/ubuntu/project") {
					t.Fatalf("duplicate check for %q: %v", other, diags)
				}
			}
			state := instanceResourceModel{Name: types.StringValue("vm"), Mounts: []mountConfigModel{mount}}
			if err := r.applyMountChanges(ctx, ctx, &state, nil); err != nil ||
				len(c.attached) != 0 || !reflect.DeepEqual(c.calls, []string{"unmount vm:" + tc.target}) {
				t.Fatalf("wrong unmount: calls=%v attached=%v err=%v", c.calls, c.attached, err)
			}
		})
	}
}

func TestTildeMountUpgrade(t *testing.T) {
	const literal = "/home/ubuntu/~/project"
	const expanded = "/home/ubuntu/project"
	ctx := context.Background()
	old := mountConfigModel{HostPath: types.StringValue("/host"), InstancePath: types.StringValue("~/project")}
	extra := mountConfigModel{HostPath: types.StringValue("/extra"), InstancePath: types.StringValue("/data")}
	c := newMountUpdateClient(map[string]string{literal: "/host"})
	r := &instanceResource{client: c, versions: models.VersionInfo{Daemon: "1.17.1"}}
	state := instanceResourceModel{Name: types.StringValue("vm"), Mounts: []mountConfigModel{old}}
	// The daemon keeps the literal key created on 1.17.0. Adding another block
	// must not move that attachment to the newly expanded path.
	if err := r.applyMountChanges(ctx, ctx, &state, []mountConfigModel{old, extra}); err != nil ||
		!reflect.DeepEqual(c.calls, []string{"mount /extra vm:/data"}) || c.attached[literal] != "/host" {
		t.Fatalf("changed literal mount: %v %v %v", c.calls, c.attached, err)
	}
	c.calls = nil
	c.attached[expanded] = "/host"
	if err := r.applyMountChanges(ctx, ctx, &state, []mountConfigModel{extra}); err == nil ||
		len(c.calls) != 0 || len(state.Mounts) != 2 {
		t.Fatalf("guessed between two possible targets: %v %v %v", c.calls, state.Mounts, err)
	}
	delete(c.attached, expanded)
	replacement := old
	replacement.InstancePath = types.StringValue(expanded)
	if err := r.applyMountChanges(ctx, ctx, &state, []mountConfigModel{replacement, extra}); err != nil ||
		!reflect.DeepEqual(c.calls, []string{"unmount vm:" + literal, "mount /host vm:" + expanded}) {
		t.Fatalf("wrong migration: %v %v %v", c.calls, c.attached, err)
	}
}

func TestTildeMountAlongsideLiteral(t *testing.T) {
	const literal = "/home/ubuntu/~/project"
	const expanded = "/home/ubuntu/project"
	ctx := context.Background()
	c := newMountUpdateClient(map[string]string{literal: "/host"})
	r := &instanceResource{client: c, versions: models.VersionInfo{Daemon: "1.17.1"}}
	tilde := mountConfigModel{HostPath: types.StringValue("/host"), InstancePath: types.StringValue("~/project")}
	other := mountConfigModel{HostPath: types.StringValue("/other"), InstancePath: types.StringValue(literal)}
	for _, configs := range [][]mountConfigModel{{tilde, other}, {other, tilde}} {
		if !r.validateMountTargets(configs).HasError() {
			t.Fatalf("accepted ambiguous tilde and literal pair: %v", configs)
		}
	}
	explicit := tilde
	explicit.InstancePath = types.StringValue(expanded)
	if d := r.validateMountTargets([]mountConfigModel{explicit, other}); d.HasError() {
		t.Fatalf("rejected distinct absolute paths: %v", d)
	}
	// A new tilde block must not introduce ambiguity with an existing
	// unmanaged literal mount of the same source.
	state := instanceResourceModel{Name: types.StringValue("vm")}
	if err := r.applyMountChanges(ctx, ctx, &state, []mountConfigModel{tilde}); err == nil || len(c.calls) != 0 {
		t.Fatalf("created ambiguous attachment: %v %v", c.calls, err)
	}
	// A different source identifies the literal mount as unrelated.
	c.attached[literal] = "/other"
	c.attached[expanded] = "/host"
	state.Mounts = []mountConfigModel{tilde}
	if err := r.applyMountChanges(ctx, ctx, &state, nil); err != nil ||
		!reflect.DeepEqual(c.calls, []string{"unmount vm:" + expanded}) || c.attached[literal] != "/other" || len(state.Mounts) != 0 {
		t.Fatalf("failed to isolate the managed target: %v %v %v", c.calls, c.attached, err)
	}
}

func TestMountColonRejectedBeforeMutation(t *testing.T) {
	ctx := context.Background()
	c := newMountUpdateClient(map[string]string{"/old": "/host"})
	r := &instanceResource{client: c, commandTimeout: time.Second}
	s := resourceSchema(r)
	typ := s.Type().TerraformType(ctx).(tftypes.Object).AttributeTypes["mounts"].(tftypes.List).ElementType
	values := resizeValues()
	values["mounts"] = []tftypes.Value{mountValue(typ, "/host", "/old")}
	state := tfsdk.State{Schema: s, Raw: resourceValue(s, values)}
	values["mounts"] = []tftypes.Value{mountValue(typ, "C:/host", "/work:a")}
	plan := tfsdk.Plan{Schema: s, Raw: resourceValue(s, values)}
	check := resource.ModifyPlanResponse{}
	r.ModifyPlan(ctx, resource.ModifyPlanRequest{Plan: plan, Config: tfsdk.Config{Schema: s, Raw: plan.Raw}, State: state}, &check)
	create := resource.CreateResponse{State: tfsdk.State{Schema: s}}
	r.Create(ctx, resource.CreateRequest{Plan: plan}, &create)
	update := resource.UpdateResponse{State: state}
	r.Update(ctx, resource.UpdateRequest{State: state, Plan: plan}, &update)
	for _, diags := range []diag.Diagnostics{check.Diagnostics, create.Diagnostics, update.Diagnostics} {
		if !diags.HasError() || !strings.Contains(diags.Errors()[0].Detail(), "colon") {
			t.Errorf("missing colon error: %v", diags)
		}
	}
	if len(c.calls) != 0 || !update.State.Raw.Equal(state.Raw) {
		t.Fatalf("changed existing mounts: %v", c.calls)
	}
	if d := r.validateMounts([]mountConfigModel{{HostPath: types.StringValue("C:/host"), InstancePath: types.StringValue("/work")}}); d.HasError() {
		t.Fatalf("rejected Windows host path: %v", d)
	}
}

func TestLegacyRelativeMountUnmountOn1171(t *testing.T) {
	ctx := context.Background()
	c := newMountUpdateClient(map[string]string{"project": "/host", "/manual": "/other"})
	r := &instanceResource{client: c, versions: models.VersionInfo{Client: "1.17.0", Daemon: "1.17.1+win"}}
	mount := mountConfigModel{HostPath: types.StringValue("/host"), InstancePath: types.StringValue("project")}
	state := instanceResourceModel{Name: types.StringValue("vm"), Mounts: []mountConfigModel{mount}}
	err := r.applyMountChanges(ctx, ctx, &state, nil)
	if err == nil || !strings.Contains(err.Error(), "1.17.1") || !strings.Contains(err.Error(), "project") ||
		len(c.calls) != 0 || !reflect.DeepEqual(state.Mounts, []mountConfigModel{mount}) {
		t.Fatalf("attempted unsafe removal: %v %v %v", c.calls, state.Mounts, err)
	}
	// Once the legacy key has been removed on the original daemon, a retry
	// can forget just that key without disturbing unrelated mounts.
	delete(c.attached, "project")
	if err := r.applyMountChanges(ctx, ctx, &state, nil); err != nil || len(state.Mounts) != 0 ||
		len(c.calls) != 0 || c.attached["/manual"] != "/other" {
		t.Fatalf("incorrect retry: %v %v %v", c.calls, c.attached, err)
	}
}
