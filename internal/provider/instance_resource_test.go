package provider

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/todoroff/terraform-provider-multipass/internal/models"
	"github.com/todoroff/terraform-provider-multipass/internal/multipasscli"
)

func validateInstanceConfig(t *testing.T, values map[string]any, wantError bool) {
	t.Helper()
	s := resourceSchema(NewInstanceResource())
	values["name"] = "vm"
	values["networks"] = []tftypes.Value{}
	values["mounts"] = []tftypes.Value{}
	server := providerserver.NewProtocol6(New("test")())()
	resp, err := server.ValidateResourceConfig(context.Background(), &tfprotov6.ValidateResourceConfigRequest{
		TypeName: "multipass_instance", Config: dynamicValue(t, resourceValue(s, values)),
	})
	if err != nil {
		t.Fatal(err)
	}
	hasError := false
	for _, diagnostic := range resp.Diagnostics {
		hasError = hasError || diagnostic.Severity == tfprotov6.DiagnosticSeverityError
	}
	if hasError != wantError {
		t.Fatalf("config %v: expected error=%t, diagnostics: %v", values, wantError, resp.Diagnostics)
	}
}

func TestCloudInitConflictRejectedDuringConfigValidation(t *testing.T) {
	validateInstanceConfig(t, map[string]any{"cloud_init_file": "init.yaml", "cloud_init": "#cloud-config"}, true)
	validateInstanceConfig(t, map[string]any{"cloud_init_file": "init.yaml"}, false)
	validateInstanceConfig(t, map[string]any{"cloud_init": "#cloud-config"}, false)
	validateInstanceConfig(t, map[string]any{"cloud_init_file": "init.yaml", "cloud_init": tftypes.UnknownValue}, false)
}

func TestInstanceRejectsReadOnlyMountConfig(t *testing.T) {
	ctx := context.Background()
	s := resourceSchema(NewInstanceResource())
	typ := s.Type().TerraformType(ctx).(tftypes.Object)
	mountType := typ.AttributeTypes["mounts"].(tftypes.List).ElementType
	for _, readOnly := range []bool{false, true} {
		mount := tftypes.NewValue(mountType, map[string]tftypes.Value{
			"host_path":     tftypes.NewValue(tftypes.String, "/host"),
			"instance_path": tftypes.NewValue(tftypes.String, "/workspace"),
			"read_only":     tftypes.NewValue(tftypes.Bool, readOnly),
		})
		config := resourceValue(s, map[string]any{"name": "vm", "networks": []tftypes.Value{}, "mounts": []tftypes.Value{mount}})
		server := providerserver.NewProtocol6(New("test")())()
		resp, err := server.ValidateResourceConfig(ctx, &tfprotov6.ValidateResourceConfigRequest{TypeName: "multipass_instance", Config: dynamicValue(t, config)})
		if err != nil {
			t.Fatal(err)
		}
		hasError := false
		for _, d := range resp.Diagnostics {
			hasError = hasError || d.Severity == tfprotov6.DiagnosticSeverityError
		}
		if hasError != readOnly {
			t.Fatalf("read_only=%t diagnostics: %v", readOnly, resp.Diagnostics)
		}
	}
}

func TestInstanceRejectsReadOnlyMountBeforeUpdating(t *testing.T) {
	ctx := context.Background()
	// No mock mutating methods are provided: any attempted unmount or mount
	// panics, proving validation happens before changing existing mounts.
	r := &instanceResource{client: &testClient{}, commandTimeout: time.Second}
	s := resourceSchema(r)
	typ := s.Type().TerraformType(ctx).(tftypes.Object)
	mountType := typ.AttributeTypes["mounts"].(tftypes.List).ElementType
	mount := tftypes.NewValue(mountType, map[string]tftypes.Value{
		"host_path":     tftypes.NewValue(tftypes.String, "/host"),
		"instance_path": tftypes.NewValue(tftypes.String, "/workspace"),
		"read_only":     tftypes.NewValue(tftypes.Bool, true),
	})
	values := map[string]any{"id": "vm", "name": "vm", "networks": []tftypes.Value{}, "mounts": []tftypes.Value{}}
	state := tfsdk.State{Schema: s, Raw: resourceValue(s, values)}
	values["mounts"] = []tftypes.Value{mount}
	resp := resource.UpdateResponse{State: state}
	r.Update(ctx, resource.UpdateRequest{Plan: tfsdk.Plan{Schema: s, Raw: resourceValue(s, values)}, State: state}, &resp)
	if !resp.Diagnostics.HasError() {
		t.Fatal("expected read-only mount rejection")
	}
}

func TestInstanceCloudInitResult(t *testing.T) {
	exitErr := cloudInitCLIExit(t, 2)
	degraded := func(stdout string) error {
		return &multipasscli.CLIError{Command: "exec vm -- cloud-init status --format json", Stdout: stdout, Err: exitErr}
	}
	for _, tc := range []struct {
		name         string
		wait         bool
		waitErr      error
		warning      bool
		queryFailure bool
	}{
		{"legacy success without JSON support", true, nil, false, false},
		{"failure", true, errors.New("cloud-init exited 1"), false, false},
		{"timeout", true, context.DeadlineExceeded, false, false},
		{"cancelled", true, context.Canceled, false, false},
		{"disabled", false, nil, false, false},
		{"hostname warning", true, degraded(`{"status":"done","errors":[],"recoverable_errors":{"WARNING":["Failed to set the hostname"]}}`), true, false},
		{"deprecation", true, degraded(`{"status":"done","errors":[],"recoverable_errors":{"DEPRECATED":["Deprecated config"]}}`), true, false},
		{"failed module", true, degraded(`{"status":"done","errors":["scripts-user failed"],"recoverable_errors":{"WARNING":["Failed to set the hostname"]}}`), false, false},
		{"recoverable error", true, degraded(`{"status":"done","errors":[],"recoverable_errors":{"ERROR":["Failed config"],"WARNING":["Failed to set the hostname"]}}`), false, false},
		{"critical error", true, degraded(`{"status":"done","errors":[],"recoverable_errors":{"CRITICAL":["Failed config"]}}`), false, false},
		{"unknown severity", true, degraded(`{"status":"done","errors":[],"recoverable_errors":{"UNKNOWN":["Unknown problem"]}}`), false, false},
		{"running", true, degraded(`{"status":"running","errors":[],"recoverable_errors":{"WARNING":["Still running"]}}`), false, false},
		{"missing errors", true, degraded(`{"status":"done","recoverable_errors":{"WARNING":["Unknown result"]}}`), false, false},
		{"null errors", true, degraded(`{"status":"done","errors":null,"recoverable_errors":{"WARNING":["Unknown result"]}}`), false, false},
		{"missing warnings", true, degraded(`{"status":"done","errors":[]}`), false, false},
		{"invalid json", true, degraded(`not json`), false, false},
		{"empty output", true, degraded(``), false, false},
		{"status query timeout", true, context.DeadlineExceeded, false, true},
		{"status query cancelled", true, context.Canceled, false, true},
		{"status query failure", true, errors.New("status query unavailable"), false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			waitCalls, statusCalls := 0, 0
			var waitExit *exec.ExitError
			queryExpected := tc.queryFailure || errors.As(tc.waitErr, &waitExit)
			r := &instanceResource{commandTimeout: time.Second, client: &testClient{
				launchInstance: func(context.Context, models.LaunchOptions) error { return nil },
				execCapture: func(_ context.Context, _ string, command []string) ([]byte, error) {
					if reflect.DeepEqual(command, []string{"cloud-init", "status", "--wait"}) {
						waitCalls++
						if queryExpected {
							return nil, &multipasscli.CLIError{Command: "exec vm -- cloud-init status --wait", Stdout: "status: done", Err: exitErr}
						}
						return nil, tc.waitErr
					}
					statusCalls++
					if !queryExpected {
						t.Fatal("JSON status must not be requested after a successful or failed legacy wait")
					}
					if !reflect.DeepEqual(command, []string{"cloud-init", "status", "--format", "json"}) {
						t.Fatalf("unexpected status command: %v", command)
					}
					return nil, tc.waitErr
				},
			}}
			s := resourceSchema(r)
			plan := tfsdk.Plan{Schema: s, Raw: resourceValue(s, map[string]any{"name": "vm", "wait_for_cloud_init": tc.wait, "networks": []tftypes.Value{}, "mounts": []tftypes.Value{}})}
			resp := resource.CreateResponse{State: tfsdk.State{Schema: s}}
			r.Create(ctx, resource.CreateRequest{Plan: plan}, &resp)
			if resp.Diagnostics.HasError() != (tc.waitErr != nil && !tc.warning) {
				t.Fatalf("diagnostics: %v", resp.Diagnostics)
			}
			foundWarning := false
			for _, d := range resp.Diagnostics {
				if d.Summary() == "cloud-init completed with warnings" {
					foundWarning = true
					if !strings.Contains(d.Detail(), "Failed to set the hostname") && !strings.Contains(d.Detail(), "Deprecated config") {
						t.Fatalf("missing guest warning: %s", d.Detail())
					}
				}
			}
			if foundWarning != tc.warning {
				t.Fatalf("warning=%t, want %t: %v", foundWarning, tc.warning, resp.Diagnostics)
			}
			var state instanceResourceModel
			if d := resp.State.Get(ctx, &state); d.HasError() {
				t.Fatal(d)
			}
			if state.ID.ValueString() != "vm" {
				t.Fatal("created VM must remain in state even when cloud-init fails")
			}
			if (waitCalls == 1) != tc.wait {
				t.Fatalf("wait calls=%d", waitCalls)
			}
			if (statusCalls == 1) != queryExpected {
				t.Fatalf("status calls=%d, expected query=%t", statusCalls, queryExpected)
			}
		})
	}
}

func TestInstanceReplacementPlan(t *testing.T) {
	ctx := context.Background()
	s := resourceSchema(NewInstanceResource())
	for _, tc := range []struct {
		name    string
		field   string
		value   any
		replace bool
	}{
		{"name", "name", "renamed-vm", true},
		{"image", "image", "24.04", true},
		{"reset_image", "image", nil, true},
		{"unchanged", "image", "22.04", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values := map[string]any{"id": "vm", "name": "vm", "image": "22.04", "networks": []tftypes.Value{}, "mounts": []tftypes.Value{}}
			prior := resourceValue(s, values)
			values[tc.field] = tc.value
			next := resourceValue(s, values)
			delete(values, "id")
			server := providerserver.NewProtocol6(New("test")())()
			resp, err := server.PlanResourceChange(ctx, &tfprotov6.PlanResourceChangeRequest{TypeName: "multipass_instance", PriorState: dynamicValue(t, prior), ProposedNewState: dynamicValue(t, next), Config: dynamicValue(t, resourceValue(s, values))})
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range resp.Diagnostics {
				if d.Severity == tfprotov6.DiagnosticSeverityError {
					t.Fatalf("%s: %s", d.Summary, d.Detail)
				}
			}
			if (len(resp.RequiresReplace) > 0) != tc.replace {
				t.Fatalf("replacement paths: %v, want replacement=%t", resp.RequiresReplace, tc.replace)
			}
		})
	}
}

func TestEmptyInstanceNameRejectedBeforeLaunch(t *testing.T) {
	ctx := context.Background()
	r := &instanceResource{client: &testClient{}, commandTimeout: time.Second}
	s := resourceSchema(r)
	for _, name := range []any{"", tftypes.UnknownValue} {
		values := map[string]any{"name": name, "networks": []tftypes.Value{}, "mounts": []tftypes.Value{}}
		if name == "" {
			server := providerserver.NewProtocol6(New("test")())()
			v, err := server.ValidateResourceConfig(ctx, &tfprotov6.ValidateResourceConfigRequest{TypeName: "multipass_instance", Config: dynamicValue(t, resourceValue(s, values))})
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, d := range v.Diagnostics {
				found = found || d.Severity == tfprotov6.DiagnosticSeverityError
			}
			if !found {
				t.Fatal("empty name accepted")
			}
		}
		resp := resource.CreateResponse{State: tfsdk.State{Schema: s}}
		r.Create(ctx, resource.CreateRequest{Plan: tfsdk.Plan{Schema: s, Raw: resourceValue(s, values)}}, &resp)
		if !resp.Diagnostics.HasError() {
			t.Fatal("invalid name reached launch")
		}
	}
}

type primaryTestClient struct {
	*testClient
	current string
	setErr  error
	sets    int
}

func (c *primaryTestClient) SetPrimary(_ context.Context, name string) error {
	c.sets++
	if c.setErr == nil {
		c.current = name
	}
	return c.setErr
}

func (c *primaryTestClient) GetPrimary(context.Context) (string, error) {
	return c.current, nil
}

func TestPrimaryFailureRetainsVMWithoutClaimingSuccess(t *testing.T) {
	ctx := context.Background()
	c := &primaryTestClient{
		testClient: &testClient{launchInstance: func(context.Context, models.LaunchOptions) error { return nil }},
		setErr:     errors.New("setting rejected"),
	}
	r := &instanceResource{client: c, commandTimeout: time.Second}
	s := resourceSchema(r)
	values := map[string]any{"name": "vm", "primary": true, "networks": []tftypes.Value{}, "mounts": []tftypes.Value{}}
	plan := tfsdk.Plan{Schema: s, Raw: resourceValue(s, values)}
	resp := resource.CreateResponse{State: tfsdk.State{Schema: s}}
	r.Create(ctx, resource.CreateRequest{Plan: plan}, &resp)
	var got instanceResourceModel
	if d := resp.State.Get(ctx, &got); d.HasError() {
		t.Fatal(d)
	}
	if !resp.Diagnostics.HasError() || got.ID.ValueString() != "vm" || got.Primary.ValueBool() || c.sets != 1 {
		t.Fatalf("state=%+v diagnostics=%v", got, resp.Diagnostics)
	}
	c.current = "vm"
	resp = resource.CreateResponse{State: tfsdk.State{Schema: s}}
	r.Create(ctx, resource.CreateRequest{Plan: plan}, &resp)
	if resp.Diagnostics.HasError() || resp.State.Get(ctx, &got).HasError() || !got.Primary.ValueBool() {
		t.Fatalf("failed to recognize effective setting: %+v, %v", got, resp.Diagnostics)
	}
}

func TestPrimaryRefreshAllowsInPlaceRetry(t *testing.T) {
	ctx := context.Background()
	c := &primaryTestClient{testClient: newResizeFixture().client, current: "another-vm"}
	r := &instanceResource{client: c, commandTimeout: time.Second}
	s := resourceSchema(r)
	values := resizeValues()
	values["primary"] = true
	plan := tfsdk.Plan{Schema: s, Raw: resourceValue(s, values)}
	state := tfsdk.State{Schema: s, Raw: plan.Raw}
	read := resource.ReadResponse{State: state}
	r.Read(ctx, resource.ReadRequest{State: state}, &read)
	var got instanceResourceModel
	if read.Diagnostics.HasError() || read.State.Get(ctx, &got).HasError() || got.Primary.ValueBool() || c.sets != 0 {
		t.Fatalf("refresh failed to detect primary drift: %+v, %v", got, read.Diagnostics)
	}
	update := resource.UpdateResponse{State: read.State}
	r.Update(ctx, resource.UpdateRequest{State: read.State, Plan: plan}, &update)
	if update.Diagnostics.HasError() || update.State.Get(ctx, &got).HasError() || !got.Primary.ValueBool() || c.current != "vm" || c.sets != 1 {
		t.Fatalf("retry failed: %+v, %v", got, update.Diagnostics)
	}
}

func TestListFallbackRetainsInfoOnlyMetadata(t *testing.T) {
	ctx := context.Background()
	f := newResizeFixture()
	f.power = "Stopped"
	getInfo := f.client.getInstance
	f.client.getInstance = func(context.Context, string) (*models.Instance, error) {
		return nil, errors.New("info unavailable")
	}
	r := &instanceResource{client: f.client, commandTimeout: time.Second}
	s := resourceSchema(r)
	values := resizeValues()
	values["image_release"], values["snapshot_count"] = "24.04", 3
	state := tfsdk.State{Schema: s, Raw: resourceValue(s, values)}
	read := resource.ReadResponse{State: state}
	r.Read(ctx, resource.ReadRequest{State: state}, &read)
	if read.Diagnostics.HasError() {
		t.Fatal(read.Diagnostics)
	}
	check := func(state tfsdk.State, release string, snapshots int64) {
		t.Helper()
		var got instanceResourceModel
		if d := state.Get(ctx, &got); d.HasError() {
			t.Fatal(d)
		}
		if got.State.ValueString() != "Stopped" || got.ImageRelease.IsUnknown() || got.ImageRelease.ValueString() != release ||
			got.SnapshotCount.IsUnknown() || got.SnapshotCount.IsNull() || got.SnapshotCount.ValueInt64() != snapshots {
			t.Fatalf("unexpected metadata: %+v", got)
		}
	}
	check(read.State, "24.04", 3)
	values["image_release"], values["snapshot_count"] = tftypes.UnknownValue, tftypes.UnknownValue
	values["auto_recover"] = true
	update := resource.UpdateResponse{State: read.State}
	r.Update(ctx, resource.UpdateRequest{State: read.State, Plan: tfsdk.Plan{Schema: s, Raw: resourceValue(s, values)}}, &update)
	if update.Diagnostics.HasError() {
		t.Fatal(update.Diagnostics)
	}
	check(update.State, "24.04", 3)

	// A full info response can legitimately report zero snapshots.
	f.client.getInstance = getInfo
	read = resource.ReadResponse{State: update.State}
	r.Read(ctx, resource.ReadRequest{State: update.State}, &read)
	if read.Diagnostics.HasError() {
		t.Fatal(read.Diagnostics)
	}
	check(read.State, "", 0)
}

func TestLaunchRecoveryExpiryRetainsOnlyObservedInstances(t *testing.T) {
	for _, status := range []string{"Starting", "Unavailable", "missing"} {
		t.Run(status, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				start := time.Now()
				launched := false
				r := &instanceResource{commandTimeout: time.Second, client: &testClient{
					launchInstance: func(context.Context, models.LaunchOptions) error {
						launched = true
						return multipasscli.ErrTimeout
					},
					listInstances: func(context.Context, bool) ([]models.Instance, error) {
						if !launched || status == "missing" {
							return nil, nil
						}
						return []models.Instance{{Name: "vm", State: status, Zone: "zone2", LastUpdated: time.Now()}}, nil
					},
					getInstance: func(context.Context, string) (*models.Instance, error) {
						t.Fatal("recovery exceeded its deadline with a new info request")
						return nil, nil
					},
				}}
				s := resourceSchema(r)
				values := map[string]any{
					"name": "vm", "primary": true, "wait_for_cloud_init": true, "zone": tftypes.UnknownValue,
					"networks": []tftypes.Value{}, "mounts": []tftypes.Value{},
				}
				resp := resource.CreateResponse{State: tfsdk.State{Schema: s}}
				r.Create(ctx, resource.CreateRequest{Plan: tfsdk.Plan{Schema: s, Raw: resourceValue(s, values)}}, &resp)
				if !resp.Diagnostics.HasError() || time.Since(start) != 5*time.Minute {
					t.Fatalf("recovery time=%s, diagnostics=%v", time.Since(start), resp.Diagnostics)
				}
				if status == "missing" {
					if !resp.State.Raw.IsNull() {
						t.Fatalf("tracked an unseen VM: %v", resp.State.Raw)
					}
					return
				}
				var got instanceResourceModel
				if resp.State.Raw.IsNull() || resp.State.Get(ctx, &got).HasError() || got.ID.ValueString() != "vm" ||
					got.State.ValueString() != status || got.Zone.ValueString() != "zone2" || got.CPUs.ValueInt64() != 1 || got.Primary.ValueBool() {
					t.Fatalf("lost partially created VM: %+v, diagnostics=%v", got, resp.Diagnostics)
				}
			})
		})
	}
}

func TestLaunchFailureOwnership(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		before, after         bool
		listErr, launchErr    error
		wantLaunch, wantState bool
	}{
		{name: "mount fails after creation", after: true, launchErr: errors.New("mount failed"), wantLaunch: true, wantState: true},
		{name: "launch fails before creation", launchErr: errors.New("invalid image"), wantLaunch: true},
		{name: "existing VM", before: true},
		{name: "preflight unavailable", listErr: errors.New("daemon unavailable")},
		{name: "concurrent name collision", after: true, launchErr: multipasscli.ErrAlreadyExists, wantLaunch: true},
		{name: "deadline before launch", after: true, launchErr: fmt.Errorf("%w: %w", multipasscli.ErrNotStarted, context.DeadlineExceeded), wantLaunch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			launched := false
			r := &instanceResource{commandTimeout: time.Second, client: &testClient{
				listInstances: func(context.Context, bool) ([]models.Instance, error) {
					if tc.listErr != nil {
						return nil, tc.listErr
					}
					if (!launched && tc.before) || (launched && tc.after) {
						return []models.Instance{{Name: "vm", State: "Running"}}, nil
					}
					return nil, nil
				},
				launchInstance: func(context.Context, models.LaunchOptions) error { launched = true; return tc.launchErr },
				execCapture: func(context.Context, string, []string) ([]byte, error) {
					t.Fatal("cloud-init must not run after launch failure")
					return nil, nil
				},
			}}
			s := resourceSchema(r)
			resp := resource.CreateResponse{State: tfsdk.State{Schema: s}}
			plan := tfsdk.Plan{Schema: s, Raw: resourceValue(s, map[string]any{"name": "vm", "wait_for_cloud_init": true, "networks": []tftypes.Value{}, "mounts": []tftypes.Value{}})}
			r.Create(context.Background(), resource.CreateRequest{Plan: plan}, &resp)
			if !resp.Diagnostics.HasError() || launched != tc.wantLaunch || !resp.State.Raw.IsNull() != tc.wantState {
				t.Fatalf("launched=%v state=%v diagnostics=%v", launched, resp.State.Raw, resp.Diagnostics)
			}
			if tc.wantState {
				var state instanceResourceModel
				if d := resp.State.Get(context.Background(), &state); d.HasError() {
					t.Fatal(d)
				}
				if state.ID.ValueString() != "vm" {
					t.Fatal("failed VM was not recorded")
				}
				if !strings.Contains(resp.Diagnostics[0].Detail(), tc.launchErr.Error()) {
					t.Fatal("original launch failure lost")
				}
			}
		})
	}
}
