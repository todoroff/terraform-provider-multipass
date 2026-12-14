package provider

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/todoroff/terraform-provider-multipass/internal/models"
	"github.com/todoroff/terraform-provider-multipass/internal/multipasscli"
)

func TestFileDownloadRetainsOwnershipAfterSourceDisappears(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(map[bool]string{false: "new_state", true: "legacy_state"}[legacy], func(t *testing.T) {
			ctx := context.Background()
			dest := filepath.Join(t.TempDir(), "shared")
			if err := os.Mkdir(dest, 0o700); err != nil {
				t.Fatal(err)
			}
			sibling := filepath.Join(dest, "keep.txt")
			if err := os.WriteFile(sibling, []byte("keep"), 0o600); err != nil {
				t.Fatal(err)
			}
			r := &fileDownloadResource{hostOS: "windows", commandTimeout: time.Second, client: &testClient{
				transferCapture: func(context.Context, multipasscli.TransferOptions) ([]byte, error) { return []byte("log data"), nil },
				getInstance: func(context.Context, string) (*models.Instance, error) {
					t.Error("refresh must not depend on the source VM")
					return nil, multipasscli.ErrNotFound
				},
			}}
			s := resourceSchema(r)
			values := map[string]any{"instance": "vm", "source": "/var/log/cloud-init.log", "destination": dest, "recursive": false, "create_parents": true, "overwrite": true}
			create := resource.CreateResponse{State: tfsdk.State{Schema: s}}
			r.Create(ctx, resource.CreateRequest{Plan: tfsdk.Plan{Schema: s, Raw: resourceValue(s, values)}}, &create)
			if create.Diagnostics.HasError() {
				t.Fatal(create.Diagnostics)
			}
			owned := filepath.Join(dest, "cloud-init.log")
			if _, err := os.Stat(owned); err != nil {
				t.Fatal(err)
			}
			state := create.State
			if legacy {
				values["id"] = "vm:/var/log/cloud-init.log->" + dest
				state.Raw = resourceValue(s, values)
			}
			read := resource.ReadResponse{State: state}
			r.Read(ctx, resource.ReadRequest{State: state}, &read)
			if read.Diagnostics.HasError() || read.State.Raw.IsNull() {
				t.Fatalf("lost ownership while the download exists: %v", read.Diagnostics)
			}
			deleted := resource.DeleteResponse{State: read.State}
			r.Delete(ctx, resource.DeleteRequest{State: read.State}, &deleted)
			if deleted.Diagnostics.HasError() {
				t.Fatal(deleted.Diagnostics)
			}
			if _, err := os.Stat(owned); !os.IsNotExist(err) {
				t.Fatalf("download still exists: %v", err)
			}
			if data, err := os.ReadFile(sibling); err != nil || string(data) != "keep" {
				t.Fatalf("unrelated file lost: %q %v", data, err)
			}
		})
	}
}

func TestFileDownloadDirectoryContents(t *testing.T) {
	for _, source := range []string{"/var/logs", "logs"} {
		t.Run(source, func(t *testing.T) {
			var archive bytes.Buffer
			tw := tar.NewWriter(&archive)
			for _, header := range []*tar.Header{{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755}, {Name: "./app.log", Typeflag: tar.TypeReg, Mode: 0o644, Size: 3}} {
				if err := tw.WriteHeader(header); err != nil {
					t.Fatal(err)
				}
				if header.Size > 0 {
					if _, err := tw.Write([]byte("log")); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := tw.Close(); err != nil {
				t.Fatal(err)
			}
			r := &fileDownloadResource{client: &testClient{
				exec: func(_ context.Context, _ string, args []string) error {
					if args[0] == "tar" && (len(args) != 6 || !reflect.DeepEqual(args[:4], []string{"tar", "-C", source, "-cf"}) || args[5] != ".") {
						t.Errorf("archive must contain directory contents: %v", args)
					}
					return nil
				},
				transferCapture: func(context.Context, multipasscli.TransferOptions) ([]byte, error) { return archive.Bytes(), nil },
			}}
			model := fileDownloadResourceModel{Instance: types.StringValue("vm"), Source: types.StringValue(source), Recursive: types.BoolValue(true), Overwrite: types.BoolValue(true), CreateParents: types.BoolValue(true)}
			dest := filepath.Join(t.TempDir(), "output")
			if d := r.downloadWithTar(context.Background(), &model, dest); d.HasError() {
				t.Fatal(d)
			}
			data, err := os.ReadFile(filepath.Join(dest, "app.log"))
			if err != nil || string(data) != "log" {
				t.Fatalf("wrong directory layout: %q %v", data, err)
			}
		})
	}
}

func TestFileDownloadSkipsCleanupWhenArchiveNeverStarted(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	startErr := fmt.Errorf("%w: %w", multipasscli.ErrNotStarted, ctx.Err())
	r := &fileDownloadResource{client: &testClient{
		exec: func(_ context.Context, _ string, args []string) error {
			if args[0] != "tar" {
				t.Fatalf("unexpected guest command after archive failed to start: %v", args)
			}
			return startErr
		},
		transferCapture: func(context.Context, multipasscli.TransferOptions) ([]byte, error) {
			t.Fatal("attempted transfer without an archive")
			return nil, nil
		},
	}}
	model := fileDownloadResourceModel{Instance: types.StringValue("vm"), Source: types.StringValue("logs")}
	_, d := r.fetchDirectoryTar(ctx, &model)
	if d.ErrorsCount() != 1 || d.Errors()[0].Detail() != startErr.Error() || d.WarningsCount() != 0 {
		t.Fatalf("expected only the original start failure, got %v", d)
	}
}

func TestFileDownloadCleansGuestArchive(t *testing.T) {
	for _, tc := range []struct {
		name, interrupt string
		cleanupFails    bool
	}{
		{"archive interrupted", "tar", false},
		{"transfer interrupted", "transfer", false},
		{"cleanup also failed", "transfer", true},
		{"only cleanup failed", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var archive string
			cleanups := 0
			r := &fileDownloadResource{client: &testClient{
				exec: func(cmdCtx context.Context, instance string, args []string) error {
					if args[0] == "tar" {
						archive = args[4]
						if tc.interrupt == "tar" {
							cancel()
						}
						return cmdCtx.Err()
					}
					if instance != "vm" || archive == "" || !reflect.DeepEqual(args, []string{"rm", "-f", archive}) {
						t.Fatalf("unexpected cleanup: %s %v", instance, args)
					}
					cleanups++
					deadline, ok := cmdCtx.Deadline()
					if cmdCtx.Err() != nil || !ok || time.Until(deadline) > 30*time.Second {
						t.Errorf("cleanup must have its own bounded context: %v, %v", cmdCtx.Err(), deadline)
					}
					if tc.cleanupFails {
						return fmt.Errorf("guest unavailable")
					}
					return nil
				},
				transferCapture: func(transferCtx context.Context, opts multipasscli.TransferOptions) ([]byte, error) {
					if tc.interrupt == "tar" || !reflect.DeepEqual(opts.Sources, []string{"vm:" + archive}) {
						t.Fatalf("unexpected archive transfer: %v", opts)
					}
					if tc.interrupt == "transfer" {
						cancel()
						return nil, transferCtx.Err()
					}
					return []byte("payload"), nil
				},
			}}
			model := fileDownloadResourceModel{Instance: types.StringValue("vm"), Source: types.StringValue("logs")}
			data, d := r.fetchDirectoryTar(ctx, &model)
			if cleanups != 1 {
				t.Fatalf("got %d cleanup attempts, want 1", cleanups)
			}
			if tc.interrupt != "" {
				if d.ErrorsCount() != 1 || d.Errors()[0].Detail() != context.Canceled.Error() {
					t.Fatalf("missing original error: %v", d)
				}
			} else if d.HasError() || string(data) != "payload" {
				t.Fatalf("successful download lost: %q, %v", data, d)
			}
			if tc.cleanupFails {
				if d.WarningsCount() != 1 || !strings.Contains(d.Warnings()[0].Detail(), archive) || !strings.Contains(d.Warnings()[0].Detail(), "guest unavailable") {
					t.Fatalf("expected cleanup warning with archive path and cause: %v", d)
				}
			} else if d.WarningsCount() != 0 {
				t.Fatalf("unexpected cleanup warning: %v", d)
			}
		})
	}
}

func TestSanitizeExtractPath(t *testing.T) {
	dest := t.TempDir()
	for _, name := range []string{".", "./app.log", "sub/file.txt", "file..txt"} {
		if _, err := sanitizeExtractPath(dest, name); err != nil {
			t.Errorf("valid path %q: %v", name, err)
		}
	}
	for _, name := range []string{"../outside", "sub/../../outside", string(os.PathSeparator) + "outside"} {
		if _, err := sanitizeExtractPath(dest, name); err == nil {
			t.Errorf("accepted unsafe path %q", name)
		}
	}
}

func TestFileDownloadUpdatePlansNewHash(t *testing.T) {
	ctx := context.Background()
	s := resourceSchema(NewFileDownloadResource())
	values := map[string]any{"id": "download", "instance": "vm", "source": "/tmp/file", "destination": "file", "recursive": false, "create_parents": true, "overwrite": false, "content_hash": "old-hash", "resolved_destination": "/file"}
	prior := resourceValue(s, values)
	values["overwrite"] = true
	next := resourceValue(s, values)
	delete(values, "id")
	delete(values, "content_hash")
	delete(values, "resolved_destination")
	server := providerserver.NewProtocol6(New("test")())()
	resp, err := server.PlanResourceChange(ctx, &tfprotov6.PlanResourceChangeRequest{TypeName: "multipass_file_download", PriorState: dynamicValue(t, prior), ProposedNewState: dynamicValue(t, next), Config: dynamicValue(t, resourceValue(s, values))})
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range resp.Diagnostics {
		if d.Severity == tfprotov6.DiagnosticSeverityError {
			t.Fatalf("%s: %s", d.Summary, d.Detail)
		}
	}
	v, err := resp.PlannedState.Unmarshal(next.Type())
	if err != nil {
		t.Fatal(err)
	}
	var attrs map[string]tftypes.Value
	if err := v.As(&attrs); err != nil {
		t.Fatal(err)
	}
	if attrs["content_hash"].IsKnown() {
		t.Fatalf("fresh download hash must be unknown, got %s", attrs["content_hash"])
	}
}

func TestFileDownloadProtectExistingPayload(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		recursive, alreadyProtected bool
	}{
		{"protect file", false, false},
		{"protect directory", true, false},
		{"change options for protected file", false, true},
		{"change options for protected directory", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dest := t.TempDir()
			file := filepath.Join(dest, "payload")
			if err := os.WriteFile(file, []byte("original"), 0o600); err != nil {
				t.Fatal(err)
			}
			owned := file
			if tc.recursive {
				owned = dest
			}
			r := &fileDownloadResource{hostOS: "windows", commandTimeout: time.Second, client: &testClient{
				exec: func(context.Context, string, []string) error { t.Fatal("unexpected archive"); return nil },
				transferCapture: func(context.Context, multipasscli.TransferOptions) ([]byte, error) {
					t.Fatal("unexpected transfer")
					return nil, nil
				},
			}}
			s := resourceSchema(r)
			values := map[string]any{
				"id": "download", "instance": "vm", "source": "/tmp/payload", "destination": dest,
				"recursive": tc.recursive, "create_parents": true, "overwrite": !tc.alreadyProtected,
				"content_hash": "old-hash", "resolved_destination": owned,
			}
			prior := resourceValue(s, values)
			values["overwrite"] = false
			if tc.alreadyProtected {
				values["create_parents"] = false
			}
			next := resourceValue(s, values)
			delete(values, "id")
			delete(values, "content_hash")
			delete(values, "resolved_destination")
			server := providerserver.NewProtocol6(New("test")())()
			resp, err := server.PlanResourceChange(ctx, &tfprotov6.PlanResourceChangeRequest{
				TypeName: "multipass_file_download", PriorState: dynamicValue(t, prior),
				ProposedNewState: dynamicValue(t, next), Config: dynamicValue(t, resourceValue(s, values)),
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(resp.Diagnostics) != 0 || len(resp.RequiresReplace) != 0 {
				t.Fatalf("unexpected diagnostics or replacement: %v %v", resp.Diagnostics, resp.RequiresReplace)
			}
			planned, err := resp.PlannedState.Unmarshal(next.Type())
			if err != nil {
				t.Fatal(err)
			}
			if !planned.Equal(next) {
				t.Errorf("protection change should keep the prior hash and destination: %s", planned)
			}
			req := resource.UpdateRequest{
				State: tfsdk.State{Schema: s, Raw: prior}, Plan: tfsdk.Plan{Schema: s, Raw: planned},
			}
			update := resource.UpdateResponse{State: req.State}
			r.Update(ctx, req, &update)
			if update.Diagnostics.HasError() || !update.State.Raw.Equal(next) {
				t.Fatalf("expected protected download in state: %v %s", update.Diagnostics, update.State.Raw)
			}
			if data, err := os.ReadFile(file); err != nil || string(data) != "original" {
				t.Fatalf("download changed: %q %v", data, err)
			}

			// For a single file the configured destination directory still exists.
			if err := os.Rename(owned, filepath.Join(t.TempDir(), "moved")); err != nil {
				t.Fatal(err)
			}
			t.Run("missing after planning", func(t *testing.T) {
				missing := resource.UpdateResponse{State: req.State}
				r.Update(ctx, req, &missing)
				if !missing.Diagnostics.HasError() || !strings.Contains(missing.Diagnostics.Errors()[0].Detail(), "plan") || !missing.State.Raw.Equal(prior) {
					t.Fatalf("expected a fresh plan to be required without changing state: %v %s", missing.Diagnostics, missing.State.Raw)
				}
				read := resource.ReadResponse{State: missing.State}
				r.Read(ctx, resource.ReadRequest{State: missing.State}, &read)
				if read.Diagnostics.HasError() || !read.State.Raw.IsNull() {
					t.Fatalf("next refresh should allow recreation: %v %s", read.Diagnostics, read.State.Raw)
				}
			})
			t.Run("type changed after planning", func(t *testing.T) {
				replacement := owned
				if !tc.recursive {
					if err := os.Mkdir(owned, 0o700); err != nil {
						t.Fatal(err)
					}
					replacement = filepath.Join(owned, "other")
				}
				if err := os.WriteFile(replacement, []byte("unrelated"), 0o600); err != nil {
					t.Fatal(err)
				}
				changed := resource.UpdateResponse{State: req.State}
				r.Update(ctx, req, &changed)
				if !changed.Diagnostics.HasError() || !strings.Contains(changed.Diagnostics.Errors()[0].Detail(), "changed type") || !changed.State.Raw.Equal(prior) {
					t.Errorf("update should reject the replacement and keep prior state: %v", changed.Diagnostics)
				}
				read := resource.ReadResponse{State: req.State}
				r.Read(ctx, resource.ReadRequest{State: req.State}, &read)
				if !read.Diagnostics.HasError() || !strings.Contains(read.Diagnostics.Errors()[0].Detail(), "changed type") || !read.State.Raw.Equal(prior) {
					t.Errorf("refresh should reject the replacement and keep prior state: %v", read.Diagnostics)
				}
				if data, err := os.ReadFile(replacement); err != nil || string(data) != "unrelated" {
					t.Fatalf("replacement changed: %q %v", data, err)
				}
			})
		})
	}
}

func TestFileDownloadReadDetectsMissingChild(t *testing.T) {
	ctx := context.Background()
	dest := t.TempDir()
	r := &fileDownloadResource{client: &testClient{}}
	s := resourceSchema(r)
	state := tfsdk.State{Schema: s, Raw: resourceValue(s, map[string]any{"id": "download", "instance": "vm", "source": "/tmp/log.txt", "destination": dest, "recursive": false})}
	resp := resource.ReadResponse{State: state}
	r.Read(ctx, resource.ReadRequest{State: state}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if !resp.State.Raw.IsNull() {
		t.Fatal("missing child must remove resource even while destination directory exists")
	}
}

func TestDownloadTriggerReplacement(t *testing.T) {
	for _, change := range []struct {
		name     string
		triggers any
		want     bool
	}{
		{"same", map[string]tftypes.Value{"revision": tftypes.NewValue(tftypes.String, "one")}, false},
		{"changed", map[string]tftypes.Value{"revision": tftypes.NewValue(tftypes.String, "two")}, true},
		{"removed", nil, true},
		{"unknown", tftypes.UnknownValue, true},
	} {
		t.Run(change.name, func(t *testing.T) {
			ctx := context.Background()
			s := resourceSchema(NewFileDownloadResource())
			values := map[string]any{"id": "download", "instance": "vm", "source": "/tmp/file", "destination": "output", "recursive": false, "create_parents": true, "overwrite": true, "triggers": map[string]tftypes.Value{"revision": tftypes.NewValue(tftypes.String, "one")}}
			prior := resourceValue(s, values)
			values["triggers"] = change.triggers
			values["overwrite"] = false
			next := resourceValue(s, values)
			delete(values, "id")
			server := providerserver.NewProtocol6(New("test")())()
			result, err := server.PlanResourceChange(ctx, &tfprotov6.PlanResourceChangeRequest{TypeName: "multipass_file_download", PriorState: dynamicValue(t, prior), ProposedNewState: dynamicValue(t, next), Config: dynamicValue(t, resourceValue(s, values))})
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range result.Diagnostics {
				if d.Severity == tfprotov6.DiagnosticSeverityError {
					t.Fatal(d)
				}
			}
			if (len(result.RequiresReplace) > 0) != change.want {
				t.Fatal(result.RequiresReplace)
			}
			t.Logf("replacement=%t", len(result.RequiresReplace) > 0)
		})
	}
}

type directDownloadClient struct {
	multipasscli.Client
	transfer func(multipasscli.TransferOptions) error
}

func (c *directDownloadClient) Transfer(_ context.Context, opts multipasscli.TransferOptions) error {
	return c.transfer(opts)
}
func TestDirectDownloadStagesInSharedHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, recursive := range []bool{false, true} {
		var staging string
		client := &directDownloadClient{transfer: func(opts multipasscli.TransferOptions) error {
			staging = opts.Destination
			if filepath.Dir(staging) != home {
				t.Fatalf("staged outside shared home: %s", staging)
			}
			target := filepath.Join(staging, "payload")
			if recursive {
				if err := os.Mkdir(target, 0700); err != nil {
					return err
				}
				target = filepath.Join(target, "file")
			}
			return os.WriteFile(target, []byte("data"), 0600)
		}}
		r := &fileDownloadResource{client: client}
		dest := filepath.Join(t.TempDir(), "output")
		model := fileDownloadResourceModel{Instance: types.StringValue("vm"), Source: types.StringValue("/payload"), Recursive: types.BoolValue(recursive), CreateParents: types.BoolValue(true), Overwrite: types.BoolValue(true)}
		if d := r.downloadDirect(context.Background(), &model, dest); d.HasError() {
			t.Fatal(d)
		}
		if _, err := os.Stat(staging); !os.IsNotExist(err) {
			t.Fatalf("staging not cleaned: %v", err)
		}
		if recursive {
			dest = filepath.Join(dest, "file")
		}
		if data, err := os.ReadFile(dest); err != nil || string(data) != "data" {
			t.Fatalf("%q %v", data, err)
		}
	}
}

func TestDirectoryDownloadPreservesPreviousCopyOnFailure(t *testing.T) {
	for _, kind := range []string{"symlink", "truncated", "missing source", "success"} {
		t.Run(kind, func(t *testing.T) {
			dest := filepath.Join(t.TempDir(), "output")
			if err := os.Mkdir(dest, 0700); err != nil {
				t.Fatal(err)
			}
			old := filepath.Join(dest, "previous")
			if err := os.WriteFile(old, []byte("backup"), 0600); err != nil {
				t.Fatal(err)
			}
			model := fileDownloadResourceModel{Overwrite: types.BoolValue(true), CreateParents: types.BoolValue(true)}
			var archive bytes.Buffer
			tw := tar.NewWriter(&archive)
			if err := tw.WriteHeader(&tar.Header{Name: "new", Typeflag: tar.TypeReg, Mode: 0600, Size: 3}); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write([]byte("new")); err != nil {
				t.Fatal(err)
			}
			if kind == "symlink" {
				if err := tw.WriteHeader(&tar.Header{Name: "latest", Typeflag: tar.TypeSymlink, Linkname: "new"}); err != nil {
					t.Fatal(err)
				}
			}
			if err := tw.Close(); err != nil {
				t.Fatal(err)
			}
			data := archive.Bytes()
			if kind == "truncated" {
				data = data[:513]
			}
			r := &fileDownloadResource{}
			d := r.writeDirectoryFromTar(data, dest, &model)
			if kind == "missing source" { // Restore old contents before exercising the direct-copy failure.
				if err := os.WriteFile(old, []byte("backup"), 0600); err != nil {
					t.Fatal(err)
				}
				d = r.copyDirectory(filepath.Join(t.TempDir(), "missing"), dest, &model)
			}
			if d.HasError() != (kind != "success") {
				t.Fatal(d)
			}
			if kind != "success" {
				if data, err := os.ReadFile(old); err != nil || string(data) != "backup" {
					t.Fatalf("previous copy lost: %q %v", data, err)
				}
			} else {
				if _, err := os.Stat(old); !os.IsNotExist(err) {
					t.Fatal("old output remains")
				}
				if data, err := os.ReadFile(filepath.Join(dest, "new")); err != nil || string(data) != "new" {
					t.Fatalf("new copy invalid: %q %v", data, err)
				}
			}
			entries, err := os.ReadDir(filepath.Dir(dest))
			if err != nil || len(entries) != 1 {
				t.Fatalf("temporary copies leaked: %v %v", entries, err)
			}
		})
	}
}

func TestDirectoryDownloadPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits are not supported on Windows")
	}
	for _, existingMode := range []os.FileMode{0, 0o750, 0o700, 0o555} {
		t.Run(fmt.Sprintf("%o", existingMode), func(t *testing.T) {
			parent := t.TempDir()
			dest := filepath.Join(parent, "output")
			want := existingMode
			if existingMode == 0 {
				control := filepath.Join(parent, "control")
				if err := os.Mkdir(control, 0o755); err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(control)
				if err != nil {
					t.Fatal(err)
				}
				want = info.Mode().Perm()
			} else {
				if err := os.Mkdir(dest, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(dest, existingMode); err != nil {
					t.Fatal(err)
				}
			}
			t.Cleanup(func() { _ = os.Chmod(dest, 0o700) })
			model := fileDownloadResourceModel{Overwrite: types.BoolValue(true), CreateParents: types.BoolValue(true)}
			d := replaceDownloadDirectory(dest, &model, func(stage string) diag.Diagnostics {
				info, err := os.Stat(stage)
				if err != nil || info.Mode().Perm() != 0o700 {
					t.Fatalf("staging must remain private: %v %v", info, err)
				}
				if filepath.Dir(stage) != parent {
					t.Fatalf("staging must share the destination parent for read-only directory renames: %s", stage)
				}
				if err := os.WriteFile(filepath.Join(stage, "new"), []byte("data"), 0o600); err != nil {
					t.Fatal(err)
				}
				return nil
			})
			if d.HasError() {
				t.Fatal(d)
			}
			info, err := os.Stat(dest)
			if err != nil || info.Mode().Perm() != want {
				t.Fatalf("destination mode: %v %v; want %o", info, err, want)
			}
		})
	}
}

func TestRecursiveDownloadPreservesTerraformDirectory(t *testing.T) {
	cases := []struct{ destination, marker string }{
		{"module", "main.tf"},
		{"module", "project/main.tf"},
		{"module", "project/.git/config"},
		{"module", "project/nested/terraform.tfstate"},
		{".git", "config"},
		{".terraform", "providers/metadata"},
		{".terraform.lock.hcl", "keep"},
		{"main.tf", "keep"},
		{"main.tf.json", "keep"},
		{"terraform.tfstate", "keep"},
		{"terraform.tfstate.backup", "keep"},
	}
	if runtime.GOOS == "windows" {
		cases = append(cases, struct{ destination, marker string }{".git.", "config"}, struct{ destination, marker string }{".terraform ", "metadata"})
	}
	for _, tc := range cases {
		for _, operation := range []string{"replace", "destroy", "legacy destroy"} {
			t.Run(tc.destination+"/"+tc.marker+"/"+operation, func(t *testing.T) {
				root := t.TempDir()
				dest := filepath.Join(root, tc.destination)
				fixtureDir, err := filepath.Abs(dest)
				if err != nil {
					t.Fatal(err)
				}
				sentinel := filepath.Join(fixtureDir, filepath.FromSlash(tc.marker))
				if err := os.MkdirAll(filepath.Dir(sentinel), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(sentinel, []byte("configuration"), 0600); err != nil {
					t.Fatal(err)
				}
				// Every mutation in this regression is confined to this temporary module.
				if rel, err := filepath.Rel(root, dest); err != nil || !filepath.IsLocal(rel) || rel == "." {
					t.Fatal("unsafe fixture")
				}
				r := &fileDownloadResource{}
				if operation == "replace" {
					model := fileDownloadResourceModel{Overwrite: types.BoolValue(true), CreateParents: types.BoolValue(true)}
					source := filepath.Join(root, "source")
					if err := os.Mkdir(source, 0700); err != nil {
						t.Fatal(err)
					}
					if d := r.copyDirectory(source, dest, &model); !d.HasError() {
						t.Error("module directory accepted for replacement")
					}
				} else {
					s := resourceSchema(r)
					values := map[string]any{"id": "download", "destination": dest, "recursive": true}
					if operation == "destroy" {
						values["resolved_destination"] = dest
					}
					state := tfsdk.State{Schema: s, Raw: resourceValue(s, values)}
					resp := resource.DeleteResponse{State: state}
					r.Delete(context.Background(), resource.DeleteRequest{State: state}, &resp)
					if !resp.Diagnostics.HasError() || resp.State.Raw.IsNull() {
						t.Error("unsafe destroy did not retain state with an error")
					}
				}
				if data, err := os.ReadFile(sentinel); err != nil || string(data) != "configuration" {
					t.Fatalf("Terraform configuration lost: %q %v", data, err)
				}
			})
		}
	}
}

func TestRecursiveDownloadRejectsBroadPaths(t *testing.T) {
	root := t.TempDir()
	working := filepath.Join(root, "project")
	home := filepath.Join(root, "home")
	for _, dir := range []string{working, home} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(working)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	destinations := []string{".", "..", filepath.Join(working, "child", ".."), home, root, filepath.VolumeName(working) + string(os.PathSeparator)}
	for _, marker := range []string{".git", ".GIT", ".terraform", ".terraform.lock.hcl", "main.tf", "main.tf.json", "terraform.tfstate", "terraform.tfstate.backup"} {
		destinations = append(destinations, filepath.Join(root, marker))
	}
	if runtime.GOOS == "windows" {
		destinations = append(destinations, filepath.Join(root, ".git."), filepath.Join(root, ".terraform "))
	}
	for _, dest := range destinations {
		t.Run(dest, func(t *testing.T) {
			if err := validateDownloadDirectory(dest); err == nil {
				t.Fatalf("accepted broad path %q", dest)
			}
			r := &fileDownloadResource{client: &directDownloadClient{transfer: func(multipasscli.TransferOptions) error {
				t.Fatal("unsafe download reached transfer")
				return nil
			}}}
			model := fileDownloadResourceModel{Instance: types.StringValue("vm"), Source: types.StringValue("/payload"), Destination: types.StringValue(dest), Recursive: types.BoolValue(true)}
			if d := r.downloadAndWrite(context.Background(), &model); !d.HasError() || d[0].Summary() != "Unsafe recursive destination" {
				t.Fatalf("wrong diagnostic for unsafe destination: %v", d)
			}
		})
	}
	for _, dest := range []string{filepath.Join(working, "downloads"), filepath.Join(home, "downloads"), filepath.Join(root, "output")} {
		if err := validateDownloadDirectory(dest); err != nil {
			t.Fatalf("dedicated output rejected: %v", err)
		}
	}
	t.Run("symlink to protected directory", func(t *testing.T) {
		link := filepath.Join(root, "home-link")
		if err := os.Symlink(home, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if err := validateDownloadDirectory(link); err == nil {
			t.Fatal("symlink bypassed protection")
		}
	})
}

func TestDownloadedFilesArePrivate(t *testing.T) {
	for _, method := range []string{"new file", "overwrite", "direct directory", "tar directory"} {
		t.Run(method, func(t *testing.T) {
			root := t.TempDir()
			dest := filepath.Join(root, "secret")
			r := &fileDownloadResource{}
			model := fileDownloadResourceModel{Source: types.StringValue("/secret"), Overwrite: types.BoolValue(true), CreateParents: types.BoolValue(true)}
			switch method {
			case "new file", "overwrite":
				if method == "overwrite" {
					if err := os.WriteFile(dest, []byte("previous longer content"), 0644); err != nil {
						t.Fatal(err)
					}
					if err := os.Chmod(dest, 0644); err != nil {
						t.Fatal(err)
					}
				}
				if d := r.writeFileBytes([]byte("secret"), dest, &model); d.HasError() {
					t.Fatal(d)
				}
			case "direct directory":
				source := filepath.Join(root, "source")
				if err := os.Mkdir(source, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(source, "secret"), []byte("secret"), 0644); err != nil {
					t.Fatal(err)
				}
				if d := r.copyDirectory(source, dest, &model); d.HasError() {
					t.Fatal(d)
				}
				dest = filepath.Join(dest, "secret")
			case "tar directory":
				var archive bytes.Buffer
				tw := tar.NewWriter(&archive)
				if err := tw.WriteHeader(&tar.Header{Name: "secret", Typeflag: tar.TypeReg, Mode: 0644, Size: 6}); err != nil {
					t.Fatal(err)
				}
				if _, err := tw.Write([]byte("secret")); err != nil {
					t.Fatal(err)
				}
				if err := tw.Close(); err != nil {
					t.Fatal(err)
				}
				if d := r.writeDirectoryFromTar(archive.Bytes(), dest, &model); d.HasError() {
					t.Fatal(d)
				}
				dest = filepath.Join(dest, "secret")
			}
			if data, err := os.ReadFile(dest); err != nil || string(data) != "secret" {
				t.Fatalf("content=%q error=%v", data, err)
			}
			info, err := os.Stat(dest)
			if err != nil {
				t.Fatal(err)
			}
			if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
				t.Fatalf("download exposes secrets: mode=%o, want 600", info.Mode().Perm())
			}
		})
	}
}

func TestDownloadDirectoryValidationDoesNotFollowNestedLinks(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "project")
	dest := filepath.Join(root, "output")
	for _, dir := range []string{project, dest} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(project, "main.tf"), []byte("configuration"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(project, filepath.Join(dest, "link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := validateDownloadDirectory(dest); err != nil {
		t.Fatalf("followed nested symlink: %v", err)
	}
}

func TestDownloadDirectoryValidationRejectsUnreadableTree(t *testing.T) {
	dest := t.TempDir()
	file := filepath.Join(dest, "regular-file")
	if err := os.WriteFile(file, []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := validateDownloadDirectory(file); err == nil {
		t.Fatal("accepted regular file as directory")
	}
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("POSIX permissions require an unprivileged user")
	}
	nested := filepath.Join(dest, "unreadable")
	if err := os.Mkdir(nested, 0000); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(nested, 0700)
	if err := validateDownloadDirectory(dest); err == nil {
		t.Fatal("unreadable subtree accepted")
	}
}

func TestDirectoryDownloadRejectsProjectPayload(t *testing.T) {
	for _, method := range []string{"direct", "tar"} {
		for _, existing := range []bool{false, true} {
			for _, marker := range []string{"project/main.tf", "project/.git/config"} {
				t.Run(fmt.Sprintf("%s/existing=%v/%s", method, existing, marker), func(t *testing.T) {
					parent := t.TempDir()
					dest := filepath.Join(parent, "output")
					previous := filepath.Join(dest, "previous")
					if existing {
						if err := os.Mkdir(dest, 0700); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(previous, []byte("keep"), 0600); err != nil {
							t.Fatal(err)
						}
					}
					r := &fileDownloadResource{}
					model := fileDownloadResourceModel{Overwrite: types.BoolValue(true), CreateParents: types.BoolValue(true)}
					var d diag.Diagnostics
					if method == "direct" {
						source := t.TempDir()
						file := filepath.Join(source, filepath.FromSlash(marker))
						if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(file, []byte("project"), 0600); err != nil {
							t.Fatal(err)
						}
						d = r.copyDirectory(source, dest, &model)
					} else {
						var archive bytes.Buffer
						writer := tar.NewWriter(&archive)
						if err := writer.WriteHeader(&tar.Header{Name: marker, Typeflag: tar.TypeReg, Mode: 0600, Size: 7}); err != nil {
							t.Fatal(err)
						}
						if _, err := writer.Write([]byte("project")); err != nil {
							t.Fatal(err)
						}
						if err := writer.Close(); err != nil {
							t.Fatal(err)
						}
						d = r.writeDirectoryFromTar(archive.Bytes(), dest, &model)
					}
					if !d.HasError() || d[0].Summary() != "Unsafe recursive download" {
						t.Errorf("unsafe payload accepted: %v", d)
					}
					wantEntries := 0
					if existing {
						wantEntries = 1
						if contents, err := os.ReadFile(previous); err != nil || string(contents) != "keep" {
							t.Errorf("previous download lost: %q %v", contents, err)
						}
						entries, err := os.ReadDir(dest)
						if err != nil || len(entries) != 1 {
							t.Errorf("unsafe payload installed: %v %v", entries, err)
						}
					} else if _, err := os.Stat(dest); !os.IsNotExist(err) {
						t.Errorf("destination installed: %v", err)
					}
					entries, err := os.ReadDir(parent)
					if err != nil || len(entries) != wantEntries {
						t.Errorf("staging or backup leaked: %v %v", entries, err)
					}
				})
			}
		}
	}
}
