package provider

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/todoroff/terraform-provider-multipass/internal/models"
	"github.com/todoroff/terraform-provider-multipass/internal/multipasscli"
)

func TestMountUpdateRechecksEmptyReport(t *testing.T) {
	for _, report := range []string{"visible", "info failed", "disabled again"} {
		t.Run(report, func(t *testing.T) {
			ctx := context.Background()
			c := newMountUpdateClient(map[string]string{"/data": "/host"})
			get := c.getInstance
			reads := 0
			c.getInstance = func(ctx context.Context, name string) (*models.Instance, error) {
				reads++
				if reads == 1 {
					// Privileged mounts were disabled during info, then enabled
					// before the setting could be read.
					return &models.Instance{Name: name, State: "Running"}, nil
				}
				switch report {
				case "info failed":
					return nil, errors.New("info failed")
				case "disabled again":
					c.disabled = true
					return &models.Instance{Name: name, State: "Running"}, nil
				}
				return get(ctx, name)
			}
			r := &instanceResource{client: c}
			mount := mountConfigModel{HostPath: types.StringValue("/host"), InstancePath: types.StringValue("/data")}
			state := instanceResourceModel{Name: types.StringValue("vm"), Mounts: []mountConfigModel{mount}}
			err := r.applyMountChanges(ctx, ctx, &state, nil)
			if report == "visible" {
				if err != nil || len(state.Mounts) != 0 || len(c.attached) != 0 || !reflect.DeepEqual(c.calls, []string{"unmount vm:/data"}) {
					t.Fatalf("missed persisted mount: calls=%v attached=%v state=%v err=%v", c.calls, c.attached, state.Mounts, err)
				}
			} else if err == nil || len(c.calls) != 0 || !reflect.DeepEqual(state.Mounts, []mountConfigModel{mount}) {
				t.Fatalf("discarded unverified mount: calls=%v state=%v err=%v", c.calls, state.Mounts, err)
			}
		})
	}
}

// Multipass can skip umount without reporting an error during a zone outage.
type skippedUnmountClient struct{ *auditMountClient }

func (c *skippedUnmountClient) Unmount(_ context.Context, instance string, mount models.Mount) error {
	c.calls = append(c.calls, "unmount "+instance+":"+mount.InstancePath)
	return nil
}

func TestMountUpdateVerifiesUnmount(t *testing.T) {
	for _, after := range []string{"still mounted", "zone unavailable", "info failed", "info failed once"} {
		t.Run(after, func(t *testing.T) {
			ctx := context.Background()
			c := newMountUpdateClient(map[string]string{"/data": "/host", "/manual": "/other"})
			get := c.getInstance
			c.getInstance = func(ctx context.Context, name string) (*models.Instance, error) {
				if len(c.calls) > 0 {
					switch after {
					case "zone unavailable":
						return &models.Instance{Name: name, State: "Unavailable"}, nil
					case "info failed once":
						c.getInstance = get
						fallthrough
					case "info failed":
						return nil, errors.New("info failed")
					}
				}
				return get(ctx, name)
			}
			r := &instanceResource{client: &skippedUnmountClient{c}, commandTimeout: time.Second, versions: zoneVersions}
			s := resourceSchema(r)
			typ := s.Type().TerraformType(ctx).(tftypes.Object).AttributeTypes["mounts"].(tftypes.List).ElementType
			values := resizeValues()
			values["mounts"] = []tftypes.Value{mountValue(typ, "/host", "/data")}
			state := tfsdk.State{Schema: s, Raw: resourceValue(s, values)}
			plan := tfsdk.Plan{Schema: s, Raw: resourceValue(s, resizeValues())}
			resp := resource.UpdateResponse{State: state}
			r.Update(ctx, resource.UpdateRequest{State: state, Plan: plan}, &resp)
			if !resp.Diagnostics.HasError() || !resp.State.Raw.Equal(state.Raw) || !reflect.DeepEqual(c.calls, []string{"unmount vm:/data"}) {
				t.Fatalf("discarded unconfirmed mount: calls=%v state=%s diagnostics=%v", c.calls, resp.State.Raw, resp.Diagnostics)
			}

			// A later apply after the outage must still attempt removal.
			r.client, c.getInstance = c, get
			retry := resource.UpdateResponse{State: resp.State}
			r.Update(ctx, resource.UpdateRequest{State: resp.State, Plan: plan}, &retry)
			var got instanceResourceModel
			if retry.Diagnostics.HasError() || retry.State.Get(ctx, &got).HasError() || len(got.Mounts) != 0 ||
				!reflect.DeepEqual(c.calls, []string{"unmount vm:/data", "unmount vm:/data"}) ||
				!reflect.DeepEqual(c.attached, map[string]string{"/manual": "/other"}) {
				t.Fatalf("retry failed: calls=%v attached=%v state=%v diagnostics=%v", c.calls, c.attached, got.Mounts, retry.Diagnostics)
			}
		})
	}
}

func TestMountUpdateRollbackAfterFailedConfirmation(t *testing.T) {
	for _, cause := range []error{errors.New("info failed"), multipasscli.ErrNotStarted, multipasscli.ErrTimeout} {
		t.Run(cause.Error(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				c := newMountUpdateClient(map[string]string{"/data": "/old", "/manual": "/other"})
				get := c.getInstance
				failedConfirmation := false
				c.getInstance = func(ctx context.Context, name string) (*models.Instance, error) {
					// The unmount succeeded. Fail only the first inspection after it.
					if len(c.calls) > 0 && !failedConfirmation {
						failedConfirmation = true
						if cause == multipasscli.ErrTimeout {
							<-ctx.Done()
						}
						return nil, cause
					}
					if ctx.Err() != nil {
						return nil, ctx.Err()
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
				plan := tfsdk.Plan{Schema: s, Raw: resourceValue(s, values)}
				failed := resource.UpdateResponse{State: state}
				r.Update(ctx, resource.UpdateRequest{State: state, Plan: plan}, &failed)
				if !failed.Diagnostics.HasError() || !strings.Contains(failed.Diagnostics.Errors()[0].Detail(), cause.Error()) {
					t.Fatalf("lost confirmation error: %v", failed.Diagnostics)
				}
				var partial instanceResourceModel
				if failed.State.Get(ctx, &partial).HasError() || len(partial.Mounts) != 0 {
					t.Fatalf("recorded a detached mount: %v", partial.Mounts)
				}

				// Reverting the configuration must remount /old after refresh.
				read := resource.ReadResponse{State: failed.State}
				r.Read(ctx, resource.ReadRequest{State: failed.State}, &read)
				rollback := resource.UpdateResponse{State: read.State}
				r.Update(ctx, resource.UpdateRequest{State: read.State, Plan: tfsdk.Plan{Schema: s, Raw: state.Raw}}, &rollback)
				if read.Diagnostics.HasError() || rollback.Diagnostics.HasError() ||
					!reflect.DeepEqual(c.calls, []string{"unmount vm:/data", "mount /old vm:/data"}) ||
					!reflect.DeepEqual(c.attached, map[string]string{"/data": "/old", "/manual": "/other"}) {
					t.Fatalf("rollback: calls=%v attached=%v diagnostics=%v %v", c.calls, c.attached, read.Diagnostics, rollback.Diagnostics)
				}
			})
		})
	}
}
