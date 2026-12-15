package provider

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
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

// Exercise the framework's computed-value planning before applying an upload.
// In particular, a local edit doesn't change Terraform's proposed state.
func planUploadUpdate(t *testing.T, state tfsdk.State, inputs map[string]any) tfsdk.Plan {
	t.Helper()
	s := resourceSchema(NewFileUploadResource())
	config := resourceValue(s, inputs)
	var prior, next map[string]tftypes.Value
	if err := state.Raw.As(&prior); err != nil {
		t.Fatal(err)
	}
	if err := config.As(&next); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"id", "content_hash", "resolved_destination", "directory"} {
		next[k] = prior[k]
	}
	server := providerserver.NewProtocol6(New("test")())()
	resp, err := server.PlanResourceChange(context.Background(), &tfprotov6.PlanResourceChangeRequest{
		TypeName: "multipass_file_upload", PriorState: dynamicValue(t, state.Raw),
		ProposedNewState: dynamicValue(t, tftypes.NewValue(config.Type(), next)), Config: dynamicValue(t, config),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Diagnostics) != 0 || len(resp.RequiresReplace) != 0 {
		t.Fatalf("unexpected diagnostics or replacement: %v %v", resp.Diagnostics, resp.RequiresReplace)
	}
	planned, err := resp.PlannedState.Unmarshal(config.Type())
	if err != nil {
		t.Fatal(err)
	}
	return tfsdk.Plan{Schema: s, Raw: planned}
}

type stoppedUploadClient struct{ *uploadOwnershipClient }

func (c *stoppedUploadClient) GetInstance(context.Context, string) (*models.Instance, error) {
	return &models.Instance{Name: "vm", State: "Stopped"}, nil
}

func TestDeferredFileUploadUpdate(t *testing.T) {
	for _, change := range []string{"hash only", "renamed source", "inline content"} {
		t.Run(change, func(t *testing.T) {
			ctx := context.Background()
			client := &uploadOwnershipClient{paths: map[string]string{
				"/shared": "directory", "/shared/old.conf": "old",
				"/shared/new.conf": "unrelated", "/shared/stream_output.dat": "unrelated",
			}}
			r := &fileUploadResource{client: &stoppedUploadClient{client}, commandTimeout: time.Second}
			s := resourceSchema(r)
			src := filepath.Join(t.TempDir(), "old.conf")
			values := map[string]any{
				"instance": "vm", "destination": "/shared", "source": src, "recursive": false, "create_parents": true,
				"id": "vm:/shared", "content_hash": hashBytes([]byte("old")),
			}
			state := tfsdk.State{Schema: s, Raw: resourceValue(s, values)}
			read := resource.ReadResponse{State: state}
			r.Read(ctx, resource.ReadRequest{State: state}, &read)
			if read.Diagnostics.HasError() || len(client.calls) != 0 || !read.State.Raw.Equal(state.Raw) {
				t.Fatalf("unexpected guest check: %v %v", client.calls, read.Diagnostics)
			}
			delete(values, "id")
			delete(values, "content_hash")
			if change == "inline content" {
				delete(values, "source")
				values["content"] = "new"
			} else {
				if change == "renamed source" {
					src = filepath.Join(filepath.Dir(src), "new.conf")
					values["source"] = src
				}
				if err := os.WriteFile(src, []byte("new"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			r.client = client
			plan := planUploadUpdate(t, read.State, values)
			var model fileUploadResourceModel
			if d := plan.Get(ctx, &model); d.HasError() {
				t.Fatal(d)
			}
			if !model.ResolvedDestination.IsUnknown() || !model.Directory.IsUnknown() {
				t.Fatalf("deferred ownership must be unknown during update: %s", plan.Raw)
			}
			update := resource.UpdateResponse{State: read.State}
			r.Update(ctx, resource.UpdateRequest{State: read.State, Plan: plan}, &update)
			if update.Diagnostics.HasError() {
				t.Fatal(update.Diagnostics)
			}
			if d := update.State.Get(ctx, &model); d.HasError() {
				t.Fatal(d)
			}
			if model.ResolvedDestination.ValueString() != "/shared/old.conf" || !model.Directory.Equal(types.BoolValue(false)) ||
				client.paths["/shared/old.conf"] != "new" || client.paths["/shared/new.conf"] != "unrelated" ||
				client.paths["/shared/stream_output.dat"] != "unrelated" {
				t.Fatalf("update changed ownership: %v %s", client.paths, update.State.Raw)
			}
			if next := planUploadUpdate(t, update.State, values); !next.Raw.Equal(update.State.Raw) {
				t.Fatalf("unexpected second update: %s", next.Raw)
			}
		})
	}
}

func TestLegacyFileUploadMissingDestination(t *testing.T) {
	for _, mode := range []string{"source", "inline", "missing VM"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			client := &uploadOwnershipClient{paths: map[string]string{}}
			r := &fileUploadResource{client: client, commandTimeout: time.Second}
			s := resourceSchema(r)
			values := map[string]any{
				"instance": "vm", "destination": "/shared", "recursive": false, "create_parents": true,
				"id": "vm:/shared", "content_hash": hashBytes([]byte("old")),
			}
			child := "/shared/old.conf"
			if mode == "inline" {
				values["content"] = "old"
				child = "/shared/stream_output.dat"
			} else {
				src := filepath.Join(t.TempDir(), "old.conf")
				if err := os.WriteFile(src, []byte("old"), 0o600); err != nil {
					t.Fatal(err)
				}
				values["source"] = src
			}
			// The 2.1 state cannot distinguish /shared from a file inside it.
			state := tfsdk.State{Schema: s, Raw: resourceValue(s, values)}
			delete(values, "id")
			delete(values, "content_hash")
			if mode == "missing VM" {
				r.client = &testClient{getInstance: func(context.Context, string) (*models.Instance, error) {
					return nil, multipasscli.ErrNotFound
				}}
			}
			read := resource.ReadResponse{State: state}
			r.Read(ctx, resource.ReadRequest{State: state}, &read)
			var model fileUploadResourceModel
			if read.Diagnostics.HasError() || read.Diagnostics.WarningsCount() != 1 || read.State.Get(ctx, &model).HasError() ||
				!model.ResolvedDestination.IsNull() || model.ContentHash.ValueString() != hashBytes([]byte("old")) {
				t.Fatalf("refresh guessed an unrecorded destination: %s %v", read.State.Raw, read.Diagnostics)
			}
			if plan := planUploadUpdate(t, read.State, values); !plan.Raw.Equal(read.State.Raw) {
				t.Fatalf("missing destination scheduled a transfer: %s", plan.Raw)
			}

			// An unrelated edit must not turn the missing parent into a file either.
			r.client = client
			values["create_parents"] = false
			update := resource.UpdateResponse{State: read.State}
			r.Update(ctx, resource.UpdateRequest{State: read.State, Plan: planUploadUpdate(t, read.State, values)}, &update)
			if !update.Diagnostics.HasError() || !update.State.Raw.Equal(read.State.Raw) || len(client.paths) != 0 {
				t.Fatalf("update wrote to an unknown path: %v %v", client.paths, update.Diagnostics)
			}
			calls := len(client.calls)
			del := resource.DeleteResponse{State: read.State}
			r.Delete(ctx, resource.DeleteRequest{State: read.State}, &del)
			if del.Diagnostics.HasError() || len(client.calls) != calls {
				t.Fatalf("destroy acted on an unknown path: %v %v", client.calls[calls:], del.Diagnostics)
			}

			// Recreating the parent resolves the old basename and permits restoration.
			values["create_parents"] = true
			client.paths["/shared"] = "directory"
			state = read.State
			read = resource.ReadResponse{State: state}
			r.Read(ctx, resource.ReadRequest{State: state}, &read)
			if len(read.Diagnostics) != 0 || read.State.Get(ctx, &model).HasError() ||
				model.ResolvedDestination.ValueString() != child || !pendingUploadRestoration(&model) {
				t.Fatalf("missing child was not identified: %s %v", read.State.Raw, read.Diagnostics)
			}
			update = resource.UpdateResponse{State: read.State}
			r.Update(ctx, resource.UpdateRequest{State: read.State, Plan: planUploadUpdate(t, read.State, values)}, &update)
			if update.Diagnostics.HasError() || client.paths[child] != "old" || client.paths["/shared"] != "directory" {
				t.Fatalf("restored the wrong file: %v %v", client.paths, update.Diagnostics)
			}
		})
	}
}

func TestLegacyFileUploadDoesNotAdoptReplacement(t *testing.T) {
	for _, mode := range []string{"refresh", "deferred update"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			client := &uploadOwnershipClient{paths: map[string]string{}}
			r := &fileUploadResource{client: client, commandTimeout: time.Second}
			s := resourceSchema(r)
			state := tfsdk.State{Schema: s, Raw: resourceValue(s, map[string]any{
				"id": "vm:/shared", "instance": "vm", "destination": "/shared", "recursive": false,
				"create_parents": true, "content": "old", "content_hash": hashBytes([]byte("old")),
			})}
			inputs := map[string]any{"instance": "vm", "destination": "/shared", "content": "new"}
			if mode == "deferred update" {
				r.client = &stoppedUploadClient{client}
			}
			read := resource.ReadResponse{State: state}
			r.Read(ctx, resource.ReadRequest{State: state}, &read)
			if read.Diagnostics.HasError() {
				t.Fatal(read.Diagnostics)
			}
			state = read.State
			r.client = client
			if mode == "deferred update" {
				update := resource.UpdateResponse{State: state}
				r.Update(ctx, resource.UpdateRequest{State: state, Plan: planUploadUpdate(t, state, inputs)}, &update)
				if !update.Diagnostics.HasError() || len(client.paths) != 0 {
					t.Fatalf("wrote to missing destination during apply: %v %v", client.paths, update.Diagnostics)
				}
				state = update.State
			}

			// A replacement can occupy either possible location before the next refresh.
			for _, occupied := range []string{"/shared", "/shared/stream_output.dat"} {
				client.paths["/shared"] = "directory"
				client.paths[occupied] = "unrelated"
				retry := resource.ReadResponse{State: state}
				r.Read(ctx, resource.ReadRequest{State: state}, &retry)
				if retry.Diagnostics.HasError() || retry.Diagnostics.WarningsCount() != 1 || !retry.State.Raw.Equal(state.Raw) {
					t.Fatalf("refresh claimed %s: %s %v", occupied, retry.State.Raw, retry.Diagnostics)
				}
				update := resource.UpdateResponse{State: retry.State}
				r.Update(ctx, resource.UpdateRequest{State: retry.State, Plan: planUploadUpdate(t, retry.State, inputs)}, &update)
				if !update.Diagnostics.HasError() || !update.State.Raw.Equal(state.Raw) || client.paths[occupied] != "unrelated" {
					t.Fatalf("update claimed %s: %v %v", occupied, client.paths, update.Diagnostics)
				}
				del := resource.DeleteResponse{State: update.State}
				r.Delete(ctx, resource.DeleteRequest{State: update.State}, &del)
				if del.Diagnostics.HasError() || client.paths[occupied] != "unrelated" {
					t.Fatalf("destroy removed %s: %v %v", occupied, client.paths, del.Diagnostics)
				}
			}
		})
	}
}

func TestRecordedRelativeDirectoryUpgrade(t *testing.T) {
	ctx := context.Background()
	const relative = "shared/bundle"
	const home = "/srv/guest user/" + relative
	src := filepath.Join(t.TempDir(), "bundle")
	if err := os.Mkdir(src, 0o700); err != nil {
		t.Fatal(err)
	}
	// Older exec commands may have merged into the mounted project. The
	// identically named directory under the guest home is unrelated.
	client := &uploadOwnershipClient{paths: map[string]string{
		"/mnt/project/" + relative: "directory", "/mnt/project/" + relative + "/payload": "original",
		home: "directory", home + "/payload": "unrelated",
	}}
	r := &fileUploadResource{client: client, commandTimeout: time.Second}
	s := resourceSchema(r)
	values := map[string]any{
		"instance": "vm", "destination": "shared", "source": src, "recursive": true, "create_parents": true,
		"id": "vm:shared", "content_hash": hashBytes(nil), "resolved_destination": relative, "directory": true,
	}
	state := tfsdk.State{Schema: s, Raw: resourceValue(s, values)}
	read := resource.ReadResponse{State: state}
	r.Read(ctx, resource.ReadRequest{State: state}, &read)
	if read.Diagnostics.HasError() || read.Diagnostics.WarningsCount() == 0 || !read.State.Raw.Equal(state.Raw) || len(client.calls) != 0 {
		t.Fatalf("ambiguous path was treated as owned: %v %v", client.calls, read.Diagnostics)
	}
	del := resource.DeleteResponse{State: state}
	r.Delete(ctx, resource.DeleteRequest{State: state}, &del)
	if del.Diagnostics.HasError() || del.Diagnostics.WarningsCount() == 0 || len(client.calls) != 0 {
		t.Fatalf("destroy guessed a directory: %v %v", client.calls, del.Diagnostics)
	}
	for _, k := range []string{"id", "content_hash", "resolved_destination", "directory"} {
		delete(values, k)
	}
	if next := planUploadUpdate(t, state, values); !next.Raw.Equal(state.Raw) {
		t.Fatalf("upgrade alone scheduled a write: %s", next.Raw)
	}
	if err := os.WriteFile(filepath.Join(src, "payload"), []byte("updated"), 0o600); err != nil {
		t.Fatal(err)
	}
	plan := planUploadUpdate(t, state, values)
	var model fileUploadResourceModel
	if d := plan.Get(ctx, &model); d.HasError() || !model.ResolvedDestination.IsUnknown() {
		t.Fatalf("expected destination discovery during update: %v %s", d, plan.Raw)
	}
	update := resource.UpdateResponse{State: state}
	r.Update(ctx, resource.UpdateRequest{State: state, Plan: plan}, &update)
	if !update.Diagnostics.HasError() || !update.State.Raw.Equal(state.Raw) || client.paths[home+"/payload"] != "unrelated" {
		t.Fatalf("merged into ambiguous directory: %v %v", client.paths, update.Diagnostics)
	}
	// A missing target permits a fresh upload without adopting the mounted copy.
	delete(client.paths, home)
	delete(client.paths, home+"/payload")
	update = resource.UpdateResponse{State: state}
	r.Update(ctx, resource.UpdateRequest{State: state, Plan: plan}, &update)
	if update.Diagnostics.HasError() || update.State.Get(ctx, &model).HasError() ||
		model.ResolvedDestination.ValueString() != home || client.paths[home+"/payload"] != "uploaded" {
		t.Fatalf("failed to record new directory: %v %v", client.paths, update.Diagnostics)
	}
	del = resource.DeleteResponse{State: update.State}
	r.Delete(ctx, resource.DeleteRequest{State: update.State}, &del)
	if len(del.Diagnostics) != 0 || client.paths[home] != "" || client.paths["/mnt/project/"+relative+"/payload"] != "original" {
		t.Fatalf("wrong directory removed: %v %v", client.paths, del.Diagnostics)
	}
}

func TestLegacyAbsoluteDirectoryImport(t *testing.T) {
	for _, tc := range []struct {
		name                                string
		via231, child, stopped, skipRefresh bool
	}{
		{name: "running"},
		{name: "deferred", stopped: true},
		{name: "via 2.3.1", via231: true},
		{name: "via 2.3.1 with existing child", via231: true, child: true},
		{name: "via 2.3.1 deferred", via231: true, stopped: true},
		{name: "via 2.3.1 without refresh", via231: true, skipRefresh: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			const child = "/srv/app/stream_output.dat"
			client := &uploadOwnershipClient{paths: map[string]string{
				"/srv/app": "directory", "/srv/app/keep": "original",
			}}
			if tc.child {
				client.paths[child] = "unrelated"
			}
			r := &fileUploadResource{client: client, commandTimeout: time.Second}
			s := resourceSchema(r)
			// A 2.1 import recorded the exact guest path only in destination.
			values := map[string]any{"id": "vm:/srv/app", "instance": "vm", "destination": "/srv/app"}
			if tc.via231 {
				// A refresh-only apply guessed an inline upload despite the absent payload.
				values["resolved_destination"], values["directory"] = child, false
			}
			state := tfsdk.State{Schema: s, Raw: resourceValue(s, values)}
			if tc.stopped {
				r.client = &stoppedUploadClient{client}
			}
			read := resource.ReadResponse{State: state}
			if !tc.skipRefresh {
				r.Read(ctx, resource.ReadRequest{State: state}, &read)
			}
			var model fileUploadResourceModel
			if read.Diagnostics.HasError() || read.State.Raw.IsNull() || read.State.Get(ctx, &model).HasError() {
				t.Fatalf("refresh lost the imported directory: %s %v", read.State.Raw, read.Diagnostics)
			}
			if !tc.stopped && !tc.skipRefresh {
				if model.ResolvedDestination.ValueString() != "/srv/app" || !model.Directory.ValueBool() {
					t.Fatalf("wrong import ownership: %s", read.State.Raw)
				}
			} else if !read.State.Raw.Equal(state.Raw) || len(client.calls) != 0 {
				t.Fatalf("deferred refresh inspected the guest: %v", client.calls)
			}

			r.client = client
			inputs := map[string]any{
				"instance": "vm", "destination": "/srv/app", "source": t.TempDir(), "recursive": true,
			}
			plan := planUploadUpdate(t, read.State, inputs)
			if plan.Get(ctx, &model).HasError() ||
				(!model.ResolvedDestination.IsUnknown() && model.ResolvedDestination.ValueString() != "/srv/app") ||
				(!model.Directory.IsUnknown() && !model.Directory.ValueBool()) {
				t.Fatalf("plan retained the guessed child: %s", plan.Raw)
			}
			update := resource.UpdateResponse{State: read.State}
			r.Update(ctx, resource.UpdateRequest{State: read.State, Plan: plan}, &update)
			if update.Diagnostics.HasError() || update.State.Get(ctx, &model).HasError() ||
				model.ResolvedDestination.ValueString() != "/srv/app" || !model.Directory.ValueBool() ||
				client.paths["/srv/app/payload"] != "uploaded" || client.paths["/srv/app/keep"] != "original" ||
				(tc.child && client.paths[child] != "unrelated") {
				t.Fatalf("update did not merge into the imported directory: %v %v", client.paths, update.Diagnostics)
			}
			if next := planUploadUpdate(t, update.State, inputs); !next.Raw.Equal(update.State.Raw) {
				t.Fatalf("unexpected second update: %s", next.Raw)
			}
		})
	}
}

func TestLegacyDirectoryImportWithGuessedChildOnDestroy(t *testing.T) {
	ctx := context.Background()
	client := &uploadOwnershipClient{paths: map[string]string{
		"/srv/app": "directory", "/srv/app/stream_output.dat": "old", "/srv/keep": "unrelated",
	}}
	r := &fileUploadResource{client: client}
	s := resourceSchema(r)
	state := tfsdk.State{Schema: s, Raw: resourceValue(s, map[string]any{
		"id": "vm:/srv/app", "instance": "vm", "destination": "/srv/app",
		"resolved_destination": "/srv/app/stream_output.dat", "directory": false,
	})}
	// Destroy can run without a preceding refresh.
	del := resource.DeleteResponse{State: state}
	r.Delete(ctx, resource.DeleteRequest{State: state}, &del)
	if del.Diagnostics.HasError() || !reflect.DeepEqual(client.paths, map[string]string{"/srv/keep": "unrelated"}) {
		t.Fatalf("destroy did not target the imported directory: %v %v", client.paths, del.Diagnostics)
	}
}

func TestLegacyRelativeDirectoryImportWithGuessedChild(t *testing.T) {
	ctx := context.Background()
	const home = "/srv/guest user/app"
	client := &uploadOwnershipClient{paths: map[string]string{
		"/mnt/project/app": "directory", home: "directory", home + "/payload": "unrelated",
	}}
	r := &fileUploadResource{client: client, commandTimeout: time.Second}
	s := resourceSchema(r)
	state := tfsdk.State{Schema: s, Raw: resourceValue(s, map[string]any{
		"id": "vm:app", "instance": "vm", "destination": "app",
		"resolved_destination": "app/stream_output.dat", "directory": false,
	})}
	plan := planUploadUpdate(t, state, map[string]any{
		"instance": "vm", "destination": "app", "source": t.TempDir(), "recursive": true,
	})
	update := resource.UpdateResponse{State: state}
	r.Update(ctx, resource.UpdateRequest{State: state, Plan: plan}, &update)
	if !update.Diagnostics.HasError() || client.paths[home+"/payload"] != "unrelated" {
		t.Fatalf("adopted an ambiguous relative directory: %v %v", client.paths, update.Diagnostics)
	}
	delete(client.paths, home)
	delete(client.paths, home+"/payload")
	update = resource.UpdateResponse{State: state}
	r.Update(ctx, resource.UpdateRequest{State: state, Plan: plan}, &update)
	var model fileUploadResourceModel
	if update.Diagnostics.HasError() || update.State.Get(ctx, &model).HasError() ||
		model.ResolvedDestination.ValueString() != home || client.paths[home+"/payload"] != "uploaded" {
		t.Fatalf("wrong relative import root: %v %v", client.paths, update.Diagnostics)
	}
}

func TestLegacyRelativeFileImport(t *testing.T) {
	const home = "/srv/guest user/config"
	const mounted = "/mnt/project/config"
	for _, version := range []string{"2.1", "2.3"} {
		t.Run(version, func(t *testing.T) {
			ctx := context.Background()
			client := &uploadOwnershipClient{paths: map[string]string{
				"config": "unrelated", home: "unrelated", mounted: "original",
			}}
			r := &fileUploadResource{client: client, commandTimeout: time.Second}
			s := resourceSchema(r)
			values := map[string]any{"id": "vm:config", "instance": "vm", "destination": "config"}
			// Earlier versions recorded the type but no absolute path. Before
			// 2.2, imports had neither a type nor a resolved destination.
			if version == "2.3" {
				values["directory"], values["resolved_destination"] = false, "config"
			}
			state := tfsdk.State{Schema: s, Raw: resourceValue(s, values)}
			read := resource.ReadResponse{State: state}
			r.Read(ctx, resource.ReadRequest{State: state}, &read)
			if read.Diagnostics.HasError() || read.Diagnostics.WarningsCount() == 0 || !read.State.Raw.Equal(state.Raw) || len(client.calls) != 0 {
				t.Fatalf("refresh guessed an imported file: %v %v", client.calls, read.Diagnostics)
			}
			del := resource.DeleteResponse{State: state}
			r.Delete(ctx, resource.DeleteRequest{State: state}, &del)
			if del.Diagnostics.HasError() || del.Diagnostics.WarningsCount() == 0 || len(client.calls) != 0 {
				t.Fatalf("destroy guessed an imported file: %v %v", client.calls, del.Diagnostics)
			}
			inputs := map[string]any{"instance": "vm", "destination": "config", "content": "updated"}
			plan := planUploadUpdate(t, state, inputs)
			var model fileUploadResourceModel
			if d := plan.Get(ctx, &model); d.HasError() || !model.ResolvedDestination.IsUnknown() {
				t.Fatalf("expected destination discovery during update: %v %s", d, plan.Raw)
			}
			update := resource.UpdateResponse{State: state}
			r.Update(ctx, resource.UpdateRequest{State: state, Plan: plan}, &update)
			if !update.Diagnostics.HasError() || !update.State.Raw.Equal(state.Raw) ||
				client.paths["config"] != "unrelated" || client.paths[home] != "unrelated" || client.paths[mounted] != "original" {
				t.Fatalf("adopted an unrelated file: %v %v", client.paths, update.Diagnostics)
			}
			delete(client.paths, home)
			delete(client.paths, "config")
			update = resource.UpdateResponse{State: state}
			r.Update(ctx, resource.UpdateRequest{State: state, Plan: plan}, &update)
			if update.Diagnostics.HasError() || update.State.Get(ctx, &model).HasError() ||
				model.ResolvedDestination.ValueString() != home || client.paths[home] != "updated" {
				t.Fatalf("failed to record fresh upload: %v %v", client.paths, update.Diagnostics)
			}
			del = resource.DeleteResponse{State: update.State}
			r.Delete(ctx, resource.DeleteRequest{State: update.State}, &del)
			if len(del.Diagnostics) != 0 || !reflect.DeepEqual(client.paths, map[string]string{mounted: "original"}) {
				t.Fatalf("removed the wrong file: %v %v", client.paths, del.Diagnostics)
			}
		})
	}
}

func TestNewRelativeFileImport(t *testing.T) {
	const home = "/srv/guest user/config"
	for _, mode := range []string{"running", "deferred refresh", "deferred update"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			client := &uploadOwnershipClient{paths: map[string]string{"config": "original", home: "original"}}
			r := &fileUploadResource{client: client, commandTimeout: time.Second}
			s := resourceSchema(r)
			imp := resource.ImportStateResponse{State: tfsdk.State{Schema: s, Raw: resourceValue(s, nil)}}
			r.ImportState(ctx, resource.ImportStateRequest{ID: "vm:config"}, &imp)
			if imp.Diagnostics.HasError() {
				t.Fatal(imp.Diagnostics)
			}
			state := imp.State
			if mode != "running" {
				r.client = &stoppedUploadClient{client}
				read := resource.ReadResponse{State: state}
				r.Read(ctx, resource.ReadRequest{State: state}, &read)
				if read.Diagnostics.HasError() || len(client.calls) != 0 || !read.State.Raw.Equal(state.Raw) {
					t.Fatalf("deferred import changed: %v %v", client.calls, read.Diagnostics)
				}
				r.client = client
			}
			if mode != "deferred update" {
				read := resource.ReadResponse{State: state}
				r.Read(ctx, resource.ReadRequest{State: state}, &read)
				var model fileUploadResourceModel
				if len(read.Diagnostics) != 0 || read.State.Get(ctx, &model).HasError() ||
					model.ResolvedDestination.ValueString() != home || !model.Directory.Equal(types.BoolValue(false)) {
					t.Fatalf("failed to resolve new file import: %v %v", model.ResolvedDestination, read.Diagnostics)
				}
				state = read.State
			}
			inputs := map[string]any{"instance": "vm", "destination": "config", "content": "updated"}
			plan := planUploadUpdate(t, state, inputs)
			update := resource.UpdateResponse{State: state}
			r.Update(ctx, resource.UpdateRequest{State: state, Plan: plan}, &update)
			var model fileUploadResourceModel
			if update.Diagnostics.HasError() || update.State.Get(ctx, &model).HasError() ||
				model.ResolvedDestination.ValueString() != home || client.paths[home] != "updated" {
				t.Fatalf("new import was not updated in place: %v %v", client.paths, update.Diagnostics)
			}
		})
	}
}

func TestMissingDeferredUploadImport(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"directory", "inline", "pre-2.2 directory"} {
		t.Run(mode, func(t *testing.T) {
			client := &uploadOwnershipClient{paths: map[string]string{}}
			r := &fileUploadResource{client: &stoppedUploadClient{client}, commandTimeout: time.Second}
			s := resourceSchema(r)
			values := map[string]any{"id": "vm:/srv/app", "instance": "vm", "destination": "/srv/app"}
			if mode != "pre-2.2 directory" {
				values["resolved_destination"] = "/srv/app"
			}
			state := tfsdk.State{Schema: s, Raw: resourceValue(s, values)}
			read := resource.ReadResponse{State: state}
			r.Read(ctx, resource.ReadRequest{State: state}, &read)
			if read.Diagnostics.HasError() || !read.State.Raw.Equal(state.Raw) || len(client.calls) != 0 {
				t.Fatalf("expected deferred ownership check: %v %v", client.calls, read.Diagnostics)
			}

			inputs := map[string]any{"instance": "vm", "destination": "/srv/app"}
			if mode == "inline" {
				inputs["content"] = "new"
			} else {
				inputs["source"], inputs["recursive"] = t.TempDir(), true
			}
			plan := planUploadUpdate(t, read.State, inputs)
			r.client = client
			update := resource.UpdateResponse{State: read.State}
			r.Update(ctx, resource.UpdateRequest{State: read.State, Plan: plan}, &update)
			if update.Diagnostics.ErrorsCount() != 1 || update.Diagnostics.Errors()[0].Summary() != "Unknown upload ownership" ||
				!update.State.Raw.Equal(state.Raw) || len(client.paths) != 0 {
				t.Fatalf("guessed the missing import type: %v %v %s", client.paths, update.Diagnostics, update.State.Raw)
			}

			// A missing import has no previous payload to restore or remove.
			del := resource.DeleteResponse{State: state}
			r.Delete(ctx, resource.DeleteRequest{State: state}, &del)
			if del.Diagnostics.HasError() || client.calls[len(client.calls)-1][0] == "rm" {
				t.Fatalf("destroy acted on the missing import: %v %v", client.calls, del.Diagnostics)
			}
			read = resource.ReadResponse{State: state}
			r.Read(ctx, resource.ReadRequest{State: state}, &read)
			if read.Diagnostics.HasError() || !read.State.Raw.IsNull() {
				t.Fatalf("refresh retained a missing import: %v %s", read.Diagnostics, read.State.Raw)
			}
		})
	}
}

func TestTransferredRelativeFileRemainsOwned(t *testing.T) {
	ctx := context.Background()
	client := &uploadOwnershipClient{paths: map[string]string{"config": "original"}}
	r := &fileUploadResource{client: client}
	s := resourceSchema(r)
	state := tfsdk.State{Schema: s, Raw: resourceValue(s, map[string]any{
		"id": "vm:config", "instance": "vm", "destination": "config", "content": "original",
		"directory": false, "resolved_destination": "config", "content_hash": hashBytes([]byte("original")),
	})}
	read := resource.ReadResponse{State: state}
	r.Read(ctx, resource.ReadRequest{State: state}, &read)
	if len(read.Diagnostics) != 0 || !read.State.Raw.Equal(state.Raw) {
		t.Fatalf("transferred file lost ownership: %s %v", read.State.Raw, read.Diagnostics)
	}
	del := resource.DeleteResponse{State: read.State}
	r.Delete(ctx, resource.DeleteRequest{State: read.State}, &del)
	if len(del.Diagnostics) != 0 || len(client.paths) != 0 {
		t.Fatalf("transferred file retained: %v %v", client.paths, del.Diagnostics)
	}
}

func TestNewRelativeUploadRecordsAbsoluteDirectory(t *testing.T) {
	ctx := context.Background()
	const owned = "/srv/guest user/shared/bundle"
	src := filepath.Join(t.TempDir(), "bundle")
	if err := os.Mkdir(src, 0o700); err != nil {
		t.Fatal(err)
	}
	client := &uploadOwnershipClient{paths: map[string]string{
		"shared": "directory", "/srv/guest user/shared": "directory", owned: "directory",
	}}
	r := &fileUploadResource{client: client, commandTimeout: time.Second}
	s := resourceSchema(r)
	inputs := map[string]any{"instance": "vm", "destination": "shared", "source": src, "recursive": true, "create_parents": true}
	create := resource.CreateResponse{State: tfsdk.State{Schema: s}}
	r.Create(ctx, resource.CreateRequest{Plan: tfsdk.Plan{Schema: s, Raw: resourceValue(s, inputs)}}, &create)
	var model fileUploadResourceModel
	if create.Diagnostics.HasError() || create.State.Get(ctx, &model).HasError() ||
		model.ResolvedDestination.ValueString() != owned || client.paths[owned+"/payload"] != "uploaded" {
		t.Fatalf("failed to anchor relative upload: %v %v", client.paths, create.Diagnostics)
	}
	read := resource.ReadResponse{State: create.State}
	r.Read(ctx, resource.ReadRequest{State: create.State}, &read)
	if len(read.Diagnostics) != 0 || !read.State.Raw.Equal(create.State.Raw) {
		t.Fatalf("new upload treated as ambiguous: %v", read.Diagnostics)
	}
}

func TestLegacyRecursiveUploadUpgrade(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(map[bool]string{false: "unchanged", true: "edited"}[changed], func(t *testing.T) {
			ctx := context.Background()
			src := filepath.Join(t.TempDir(), "bundle")
			if err := os.Mkdir(src, 0o700); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(src, "payload")
			if err := os.WriteFile(file, []byte("original"), 0o600); err != nil {
				t.Fatal(err)
			}
			// The 2.1.0 hash was SHA256(relative name + hex content hash).
			oldHash := hashBytes([]byte("payload" + hashBytes([]byte("original"))))
			if changed {
				if err := os.WriteFile(file, []byte("edited"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			c := &uploadOwnershipClient{paths: map[string]string{"/shared": "directory", "/shared/keep": "unrelated", "/shared/bundle": "directory", "/shared/bundle/payload": "original"}}
			r := &fileUploadResource{client: c}
			s := resourceSchema(r)
			values := map[string]any{"id": "vm:/shared", "instance": "vm", "destination": "/shared", "source": src, "recursive": true, "create_parents": true, "content_hash": oldHash}
			state := tfsdk.State{Schema: s, Raw: resourceValue(s, values)}
			read := resource.ReadResponse{State: state}
			r.Read(ctx, resource.ReadRequest{State: state}, &read)
			if read.Diagnostics.HasError() || read.Diagnostics.WarningsCount() != 1 {
				t.Fatal(read.Diagnostics)
			}
			var model fileUploadResourceModel
			if d := read.State.Get(ctx, &model); d.HasError() {
				t.Fatal(d)
			}
			newHash, err := hashDirectory(src)
			if err != nil {
				t.Fatal(err)
			}
			wantHash := newHash
			if changed {
				wantHash = oldHash
			}
			if model.ContentHash.ValueString() != wantHash || !model.ResolvedDestination.IsNull() {
				t.Fatalf("incorrect migrated state: %+v", model)
			}
			delete(values, "id")
			delete(values, "content_hash")
			planned := planUploadUpdate(t, read.State, values).Raw
			if planned.Equal(read.State.Raw) == changed {
				t.Fatalf("unexpected migration plan: %s", planned)
			}
			if changed {
				var attrs map[string]tftypes.Value
				if err := planned.As(&attrs); err != nil {
					t.Fatal(err)
				}
				if attrs["resolved_destination"].IsKnown() {
					t.Fatal("updated upload ownership must be unknown until transfer")
				}
			}
			deleted := resource.DeleteResponse{State: read.State}
			r.Delete(ctx, resource.DeleteRequest{State: read.State}, &deleted)
			if deleted.Diagnostics.HasError() || deleted.Diagnostics.WarningsCount() != 1 || len(c.calls) != 0 || c.paths["/shared/bundle/payload"] != "original" {
				t.Fatalf("ambiguous files not retained: %v %v", deleted.Diagnostics, c.paths)
			}
		})
	}
}

func TestLegacyRecursiveUpdateRecordsOnlyNewTransfer(t *testing.T) {
	ctx := context.Background()
	src := filepath.Join(t.TempDir(), "bundle")
	if err := os.Mkdir(src, 0o700); err != nil {
		t.Fatal(err)
	}
	// An older first upload created /root directly. The next transfer, like
	// Multipass 2.1.0 updates, targets /root/bundle and cannot claim /root.
	c := &uploadOwnershipClient{paths: map[string]string{"/root": "directory", "/root/old": "retained"}}
	r := &fileUploadResource{client: c}
	m := fileUploadResourceModel{ID: types.StringValue("vm:/root"), Instance: types.StringValue("vm"), Destination: types.StringValue("/root"), Source: types.StringValue(src), Recursive: types.BoolValue(true)}
	if d := r.transferUpload(ctx, &m, false); d.HasError() {
		t.Fatal(d)
	}
	if m.ResolvedDestination.ValueString() != "/root/bundle" || !m.Directory.ValueBool() {
		t.Fatalf("wrong ownership: %+v", m)
	}
	s := resourceSchema(r)
	state := tfsdk.State{Schema: s, Raw: resourceValue(s, map[string]any{"id": "vm:/root", "instance": "vm", "destination": "/root", "resolved_destination": m.ResolvedDestination.ValueString(), "directory": true, "recursive": true})}
	deleted := resource.DeleteResponse{State: state}
	r.Delete(ctx, resource.DeleteRequest{State: state}, &deleted)
	if deleted.Diagnostics.HasError() || !reflect.DeepEqual(c.paths, map[string]string{"/root": "directory", "/root/old": "retained"}) {
		t.Fatalf("legacy root was removed: %v %v", deleted.Diagnostics, c.paths)
	}
}

func TestLegacyRecursivePlansChangedInputs(t *testing.T) {
	for _, field := range []string{"source", "create_parents"} {
		t.Run(field, func(t *testing.T) {
			s := resourceSchema(NewFileUploadResource())
			values := map[string]any{"id": "vm:/shared", "instance": "vm", "destination": "/shared", "source": t.TempDir(), "recursive": true, "create_parents": true, "content_hash": hashBytes(nil)}
			prior := resourceValue(s, values)
			if field == "source" {
				values[field] = tftypes.UnknownValue
			} else {
				values[field] = false
			}
			delete(values, "id")
			delete(values, "content_hash")
			planned := planUploadUpdate(t, tfsdk.State{Schema: s, Raw: prior}, values).Raw
			var attrs map[string]tftypes.Value
			if err := planned.As(&attrs); err != nil {
				t.Fatal(err)
			}
			if attrs["resolved_destination"].IsKnown() || attrs["directory"].IsKnown() {
				t.Fatal("legacy ownership must be recomputed on update", planned)
			}
		})
	}
}
