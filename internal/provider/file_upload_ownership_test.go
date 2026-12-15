package provider

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/todoroff/terraform-provider-multipass/internal/models"
	"github.com/todoroff/terraform-provider-multipass/internal/multipasscli"
)

const testUploadMarker = "\n__MULTIPASS_UPLOAD__="

// This fixture applies Multipass's basename rule to transfers into directories.
type uploadOwnershipClient struct {
	multipasscli.Client
	paths    map[string]string
	physical map[string]string
	calls    [][]string
}

func (c *uploadOwnershipClient) GetInstance(_ context.Context, name string) (*models.Instance, error) {
	return &models.Instance{Name: name, State: "Running"}, nil
}

func (c *uploadOwnershipClient) ListInstances(context.Context, bool) ([]models.Instance, error) {
	return []models.Instance{{Name: "vm", State: "Running"}}, nil
}

func (c *uploadOwnershipClient) ExecCapture(_ context.Context, _ string, args []string) ([]byte, error) {
	c.calls = append(c.calls, args)
	if len(args) < 4 || args[0] != "sh" || args[1] != "-c" {
		return nil, fmt.Errorf("unexpected upload probe %v", args)
	}
	const home = "/srv/guest user"
	if strings.Contains(args[2], "realpath") {
		dest := args[len(args)-1]
		physical, ok := c.physical[dest]
		if !ok {
			physical = path.Clean(dest)
			if !path.IsAbs(dest) {
				physical = path.Join(home, dest)
			}
		}
		return []byte("Starting vm" + testUploadMarker + home + "\n" + physical + "\n"), nil
	}
	if strings.HasSuffix(args[2], "pwd -P") {
		return []byte("Starting vm" + testUploadMarker + home + "\n"), nil
	}
	if strings.Contains(args[2], "mktemp -d") {
		stage := strings.TrimSuffix(args[len(args)-1], "XXXXXXXXXX") + "fixture123"
		c.paths[stage] = "directory"
		return []byte("Starting vm" + testUploadMarker + stage + "\n"), nil
	}
	kind := "missing"
	if value, ok := c.paths[args[len(args)-1]]; ok {
		kind = "file"
		if value == "directory" {
			kind = value
		}
	}
	return []byte(testUploadMarker + kind), nil
}
func (c *uploadOwnershipClient) Transfer(_ context.Context, opts multipasscli.TransferOptions) error {
	_, dest, _ := strings.Cut(opts.Destination, ":")
	base := "stream_output.dat"
	data := string(opts.Stdin)
	if len(opts.Sources) > 0 {
		base = filepath.Base(opts.Sources[0])
		if !opts.Recursive {
			b, err := os.ReadFile(opts.Sources[0])
			if err != nil {
				return err
			}
			data = string(b)
		}
	}
	if c.paths[dest] == "directory" {
		dest = path.Join(dest, base)
	}
	if opts.Recursive {
		c.paths[dest] = "directory"
		c.paths[path.Join(dest, "payload")] = "uploaded"
	} else {
		c.paths[dest] = data
	}
	return nil
}
func (c *uploadOwnershipClient) Exec(_ context.Context, _ string, args []string) error {
	c.calls = append(c.calls, args)
	switch args[0] {
	case "mkdir":
		// Parent directories are implicit in this fixture.
		return nil
	case "ln", "python3":
		src, dest := args[len(args)-2], args[len(args)-1]
		if _, exists := c.paths[dest]; exists {
			return errors.New("destination already exists")
		}
		if _, exists := c.paths[src]; !exists {
			return errors.New("missing staged payload")
		}
		for p, v := range c.paths {
			if p == src || strings.HasPrefix(p, src+"/") {
				c.paths[dest+strings.TrimPrefix(p, src)] = v
			}
		}
	case "rm":
		dest := args[len(args)-1]
		if args[1] == "-f" && c.paths[dest] == "directory" {
			return fmt.Errorf("refusing directory")
		}
		for p := range c.paths {
			if p == dest || (args[1] == "-rf" && strings.HasPrefix(p, dest+"/")) {
				delete(c.paths, p)
			}
		}
	case "cp":
		src := strings.TrimSuffix(args[3], "/.")
		dest := args[4]
		for p, v := range c.paths {
			if strings.HasPrefix(p, src+"/") {
				c.paths[dest+strings.TrimPrefix(p, src)] = v
			}
		}
	default:
		return fmt.Errorf("unexpected command %v", args)
	}
	return nil
}
func TestUploadOwnsOnlyTransferredPath(t *testing.T) {
	for _, kind := range []string{"file", "inline", "directory"} {
		t.Run(kind, func(t *testing.T) {
			c := &uploadOwnershipClient{paths: map[string]string{"/shared": "directory", "/shared/keep": "unrelated"}}
			r := &fileUploadResource{client: c, commandTimeout: time.Second}
			s := resourceSchema(r)
			source := filepath.Join(t.TempDir(), "payload")
			if kind == "directory" {
				if err := os.Mkdir(source, 0700); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.WriteFile(source, []byte("file"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			values := map[string]any{"instance": "vm", "destination": "/shared", "recursive": kind == "directory", "create_parents": true}
			expected := "/shared/payload"
			if kind == "inline" {
				values["content"] = "inline"
				expected = "/shared/stream_output.dat"
			} else {
				values["source"] = source
			}
			created := resource.CreateResponse{State: tfsdk.State{Schema: s}}
			r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Schema: s, Raw: resourceValue(s, values)}}, &created)
			if created.Diagnostics.HasError() {
				t.Fatal(created.Diagnostics)
			}
			var model fileUploadResourceModel
			if d := created.State.Get(context.Background(), &model); d.HasError() {
				t.Fatal(d)
			}
			if model.ResolvedDestination.ValueString() != expected {
				t.Fatal(model.ResolvedDestination)
			}
			if kind == "directory" { // Repeated transfers must remain within the recorded root.
				if d := r.transferUpload(context.Background(), &model, false); d.HasError() {
					t.Fatal(d)
				}
				if c.paths[expected+"/payload"] != "uploaded" {
					t.Fatal(c.paths)
				}
				if _, nested := c.paths[expected+"/payload/payload"]; nested {
					t.Fatal("update nested the directory")
				}
			}
			deleted := resource.DeleteResponse{State: created.State}
			r.Delete(context.Background(), resource.DeleteRequest{State: created.State}, &deleted)
			if deleted.Diagnostics.HasError() {
				t.Fatal(deleted.Diagnostics)
			}
			flags := "-f"
			if kind == "directory" {
				flags = "-rf"
			}
			if !reflect.DeepEqual(c.calls[len(c.calls)-1], []string{"rm", flags, "--", expected}) {
				t.Fatal(c.calls)
			}
			if !reflect.DeepEqual(c.paths, map[string]string{"/shared": "directory", "/shared/keep": "unrelated"}) {
				t.Fatal(c.paths)
			}
		})
	}
}
func TestUploadLegacyOwnershipAndImport(t *testing.T) {
	c := &uploadOwnershipClient{paths: map[string]string{"/shared": "directory", "/shared/file": "data"}}
	r := &fileUploadResource{client: c}
	ctx := context.Background()
	m := fileUploadResourceModel{Instance: types.StringValue("vm"), Destination: types.StringValue("/shared"), Source: types.StringValue("file"), Recursive: types.BoolValue(false)}
	if err := r.resolveLegacyUpload(ctx, &m); err != nil || m.ResolvedDestination.ValueString() != "/shared/file" || m.Directory.ValueBool() {
		t.Fatalf("%+v %v", m, err)
	}
	m.ResolvedDestination = types.StringNull()
	m.Recursive = types.BoolValue(true)
	if !legacyRecursiveUpload(&m) {
		t.Fatal("ambiguous legacy directory not recognized")
	}
	s := resourceSchema(r)
	imp := resource.ImportStateResponse{State: tfsdk.State{Schema: s, Raw: resourceValue(s, map[string]any{})}}
	r.ImportState(ctx, resource.ImportStateRequest{ID: "vm:/shared/owned"}, &imp)
	if imp.Diagnostics.HasError() {
		t.Fatal(imp.Diagnostics)
	}
	if d := imp.State.Get(ctx, &m); d.HasError() {
		t.Fatal(d)
	}
	c.paths["/shared/owned"] = "directory"
	if err := r.resolveLegacyUpload(ctx, &m); err != nil || !m.Directory.ValueBool() {
		t.Fatalf("%+v %v", m, err)
	}
}

func TestUploadRefreshDefersGuestChecksUntilRunning(t *testing.T) {
	ctx := context.Background()
	for _, status := range []string{"Stopped", "Suspended", "Unavailable", "Starting"} {
		for _, kind := range []string{"legacy", "imported", "recorded"} {
			t.Run(status+"/"+kind, func(t *testing.T) {
				checkedInstance := false
				c := &testClient{
					getInstance: func(_ context.Context, name string) (*models.Instance, error) {
						checkedInstance = true
						return &models.Instance{Name: name, State: status}, nil
					},
					execCapture: func(context.Context, string, []string) ([]byte, error) {
						t.Fatal("refresh must not run a guest command on an inactive VM")
						return nil, nil
					},
				}
				r := &fileUploadResource{client: c}
				s := resourceSchema(r)
				values := map[string]any{"id": "vm:/shared/file", "instance": "vm", "destination": "/shared/file", "source": "file"}
				wantWarnings := 1
				if kind == "recorded" {
					values["resolved_destination"] = "/shared/file"
					values["directory"] = false
					values["content_hash"] = hashBytes([]byte("uploaded"))
					wantWarnings = 0
				}
				state := tfsdk.State{Schema: s, Raw: resourceValue(s, values)}
				if kind == "imported" {
					imp := resource.ImportStateResponse{State: tfsdk.State{Schema: s, Raw: resourceValue(s, nil)}}
					r.ImportState(ctx, resource.ImportStateRequest{ID: "vm:/shared/file"}, &imp)
					if imp.Diagnostics.HasError() {
						t.Fatal(imp.Diagnostics)
					}
					state = imp.State
				}
				read := resource.ReadResponse{State: state}
				r.Read(ctx, resource.ReadRequest{State: state}, &read)
				if !checkedInstance {
					t.Fatal("refresh skipped the instance power state check")
				}
				if read.Diagnostics.HasError() || !read.State.Raw.Equal(state.Raw) {
					t.Fatalf("refresh altered ownership: %s %v", read.State.Raw, read.Diagnostics)
				}
				if read.Diagnostics.WarningsCount() != wantWarnings {
					t.Fatalf("unexpected deferred ownership warnings: %v", read.Diagnostics)
				}
			})
		}
	}
}

func TestUploadRefreshAfterSameNameInstanceReplacement(t *testing.T) {
	ctx := context.Background()
	for _, directory := range []bool{false, true} {
		t.Run(fmt.Sprintf("directory=%t", directory), func(t *testing.T) {
			client := &uploadOwnershipClient{paths: map[string]string{"/shared": "directory", "/shared/other": "keep"}}
			r := &fileUploadResource{client: client, commandTimeout: time.Second}
			s := resourceSchema(r)
			values := map[string]any{"instance": "vm", "destination": "/shared", "create_parents": true, "recursive": directory}
			owned := "/shared/stream_output.dat"
			if directory {
				src := t.TempDir()
				values["source"] = src
				owned = path.Join("/shared", filepath.Base(src))
			} else {
				values["content"] = "config"
			}
			plan := tfsdk.Plan{Schema: s, Raw: resourceValue(s, values)}
			create := func() tfsdk.State {
				t.Helper()
				resp := resource.CreateResponse{State: tfsdk.State{Schema: s}}
				r.Create(ctx, resource.CreateRequest{Plan: plan}, &resp)
				if resp.Diagnostics.HasError() || client.paths[owned] == "" || client.paths["/shared/other"] != "keep" {
					t.Fatalf("unexpected upload: %v %v", client.paths, resp.Diagnostics)
				}
				return resp.State
			}
			state := create()
			read := resource.ReadResponse{State: state}
			r.Read(ctx, resource.ReadRequest{State: state}, &read)
			if read.Diagnostics.HasError() || !read.State.Raw.Equal(state.Raw) {
				t.Fatalf("existing upload changed: %s %v", read.State.Raw, read.Diagnostics)
			}

			// A replacement VM may still have the configured parent directory.
			client.paths = map[string]string{"/shared": "directory", "/shared/other": "keep"}
			r.Read(ctx, resource.ReadRequest{State: state}, &read)
			if read.Diagnostics.HasError() || read.State.Raw.IsNull() {
				t.Fatalf("missing owned path lost its recorded destination: %s %v", read.State.Raw, read.Diagnostics)
			}
			updatePlan := planUploadUpdate(t, read.State, values)
			if updatePlan.Raw.Equal(read.State.Raw) {
				t.Fatal("missing payload did not trigger an upload")
			}
			update := resource.UpdateResponse{State: read.State}
			r.Update(ctx, resource.UpdateRequest{State: read.State, Plan: updatePlan}, &update)
			if update.Diagnostics.HasError() || !update.State.Raw.Equal(state.Raw) || client.paths[owned] == "" || client.paths["/shared/other"] != "keep" {
				t.Fatalf("unexpected restoration: %v %v %s", client.paths, update.Diagnostics, update.State.Raw)
			}
		})
	}
}

func TestUploadRestorationRefusesReoccupiedPath(t *testing.T) {
	for _, tc := range []struct {
		name                            string
		directory, replacementDirectory bool
		missingVM                       bool
	}{
		{name: "file"},
		{name: "directory", directory: true, replacementDirectory: true},
		{name: "file replaced by directory", replacementDirectory: true},
		{name: "directory replaced by file", directory: true},
		{name: "replacement VM with file", missingVM: true},
		{name: "replacement VM with directory", directory: true, replacementDirectory: true, missingVM: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			client := &uploadOwnershipClient{paths: map[string]string{}}
			r := &fileUploadResource{client: client, commandTimeout: time.Second}
			s := resourceSchema(r)
			inputs := map[string]any{"instance": "vm", "destination": "/srv/app", "recursive": tc.directory, "create_parents": true}
			if tc.directory {
				inputs["source"] = t.TempDir()
			} else {
				inputs["content"] = "config"
			}
			created := resource.CreateResponse{State: tfsdk.State{Schema: s}}
			r.Create(ctx, resource.CreateRequest{Plan: tfsdk.Plan{Schema: s, Raw: resourceValue(s, inputs)}}, &created)
			if created.Diagnostics.HasError() {
				t.Fatal(created.Diagnostics)
			}
			client.paths = map[string]string{}
			if tc.missingVM {
				r.client = &testClient{getInstance: func(context.Context, string) (*models.Instance, error) {
					return nil, multipasscli.ErrNotFound
				}}
			}
			read := resource.ReadResponse{State: created.State}
			r.Read(ctx, resource.ReadRequest{State: created.State}, &read)
			if read.Diagnostics.HasError() || read.State.Raw.IsNull() {
				t.Fatalf("expected a pending restoration: %v", read.Diagnostics)
			}
			plan := planUploadUpdate(t, read.State, inputs)

			// A replacement image or another process filled the exact path
			// after refresh. A matching type doesn't imply ownership.
			r.client = client
			want := map[string]string{"/srv/app": "unrelated"}
			if tc.replacementDirectory {
				want = map[string]string{"/srv/app": "directory", "/srv/app/keep": "unrelated"}
			}
			for k, v := range want {
				client.paths[k] = v
			}
			update := resource.UpdateResponse{State: read.State}
			r.Update(ctx, resource.UpdateRequest{State: read.State, Plan: plan}, &update)
			if !update.Diagnostics.HasError() || !update.State.Raw.Equal(read.State.Raw) || !reflect.DeepEqual(client.paths, want) {
				t.Fatalf("restoration adopted the replacement: %v %v", client.paths, update.Diagnostics)
			}
			read = resource.ReadResponse{State: update.State}
			r.Read(ctx, resource.ReadRequest{State: update.State}, &read)
			if read.Diagnostics.HasError() || !read.State.Raw.Equal(update.State.Raw) {
				t.Fatalf("refresh must preserve pending restoration: %s %v", read.State.Raw, read.Diagnostics)
			}
			retry := resource.UpdateResponse{State: read.State}
			r.Update(ctx, resource.UpdateRequest{State: read.State, Plan: planUploadUpdate(t, read.State, inputs)}, &retry)
			if retry.Diagnostics.ErrorsCount() != 1 || retry.Diagnostics.Errors()[0].Summary() != "Upload destination occupied" ||
				!retry.State.Raw.Equal(read.State.Raw) || !reflect.DeepEqual(client.paths, want) {
				t.Fatalf("retry adopted the replacement: %v %v", client.paths, retry.Diagnostics)
			}
			deleted := resource.DeleteResponse{State: read.State}
			r.Delete(ctx, resource.DeleteRequest{State: read.State}, &deleted)
			if deleted.Diagnostics.HasError() || !reflect.DeepEqual(client.paths, want) {
				t.Fatalf("destroy removed the replacement: %v %v", client.paths, deleted.Diagnostics)
			}
		})
	}
}

func TestUploadRestoresOriginalChildAfterSourceRename(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		directory, missingVM bool
	}{
		{"missing file", false, false},
		{"missing directory", true, false},
		{"missing instance", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			directory := tc.directory
			src := filepath.Join(t.TempDir(), "new")
			paths := map[string]string{"/shared": "directory", "/shared/new": "unrelated"}
			if directory {
				if err := os.Mkdir(src, 0o700); err != nil {
					t.Fatal(err)
				}
				paths["/shared/new"] = "directory"
				paths["/shared/new/payload"] = "unrelated"
			} else if err := os.WriteFile(src, []byte("uploaded"), 0o600); err != nil {
				t.Fatal(err)
			}
			hash, err := hashPath(src, directory)
			if err != nil {
				t.Fatal(err)
			}
			client := &uploadOwnershipClient{paths: paths}
			r := &fileUploadResource{client: client, commandTimeout: time.Second}
			s := resourceSchema(r)
			// A previous source rename kept writing to /shared/old. Only that child disappeared.
			state := tfsdk.State{Schema: s, Raw: resourceValue(s, map[string]any{
				"id": "vm:/shared", "instance": "vm", "destination": "/shared", "source": src,
				"recursive": directory, "create_parents": true, "content_hash": hash,
				"resolved_destination": "/shared/old", "directory": directory,
			})}
			read := resource.ReadResponse{State: state}
			if tc.missingVM {
				r.client = &testClient{getInstance: func(context.Context, string) (*models.Instance, error) {
					return nil, multipasscli.ErrNotFound
				}}
			}
			r.Read(ctx, resource.ReadRequest{State: state}, &read)
			if read.Diagnostics.HasError() || read.State.Raw.IsNull() {
				t.Fatalf("refresh lost ownership of the original path: %v", read.Diagnostics)
			}
			// Destroy instead of restoring must not issue an rm against a
			// replacement guest or a newly occupied path.
			r.client = client
			calls := len(client.calls)
			missing := resource.DeleteResponse{State: read.State}
			r.Delete(ctx, resource.DeleteRequest{State: read.State}, &missing)
			if missing.Diagnostics.HasError() || len(client.calls) != calls {
				t.Fatalf("unexpected guest command on missing upload: %v", client.calls[calls:])
			}
			inputs := map[string]any{"instance": "vm", "destination": "/shared", "source": src, "recursive": directory, "create_parents": true}
			plan := planUploadUpdate(t, read.State, inputs)
			if plan.Raw.Equal(read.State.Raw) {
				t.Fatal("missing child did not schedule an update")
			}
			update := resource.UpdateResponse{State: read.State}
			r.Update(ctx, resource.UpdateRequest{State: read.State, Plan: plan}, &update)
			child := ""
			if directory {
				child = "/payload"
			}
			if update.Diagnostics.HasError() || !update.State.Raw.Equal(state.Raw) ||
				paths["/shared/old"+child] != "uploaded" || paths["/shared/new"+child] != "unrelated" {
				t.Fatalf("wrong path restored: %v %v", paths, update.Diagnostics)
			}
			del := resource.DeleteResponse{State: update.State}
			r.Delete(ctx, resource.DeleteRequest{State: update.State}, &del)
			if del.Diagnostics.HasError() || paths["/shared/old"] != "" || paths["/shared/new"+child] != "unrelated" {
				t.Fatalf("wrong path deleted: %v %v", paths, del.Diagnostics)
			}
		})
	}
}

type uploadTransferRecorder struct {
	*uploadOwnershipClient
	opts multipasscli.TransferOptions
}

func (c *uploadTransferRecorder) Transfer(ctx context.Context, opts multipasscli.TransferOptions) error {
	c.opts = opts
	return c.uploadOwnershipClient.Transfer(ctx, opts)
}

func TestUploadThroughSymlinkedDirectory(t *testing.T) {
	// A symlink before ".." may refer to a different tree than a cleaned path.
	// Multipass --parents rejects symlink components even when the parent exists.
	const shared = "/srv/link/../shared"
	for _, tc := range []struct {
		name, destination, want string
		directory, parents      bool
	}{
		{name: "file", destination: shared, want: shared + "/payload"},
		{name: "directory", destination: shared + "/", want: shared + "/payload", directory: true},
		{name: "missing parent", destination: "/new/payload", want: "/new/payload", parents: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &uploadTransferRecorder{uploadOwnershipClient: &uploadOwnershipClient{paths: map[string]string{
				shared: "directory", shared + "/": "directory", "/srv/shared/payload": "unrelated",
			}}}
			r := &fileUploadResource{client: client}
			src := filepath.Join(t.TempDir(), "payload")
			if tc.directory {
				if err := os.Mkdir(src, 0o700); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(src, []byte("new"), 0o600); err != nil {
				t.Fatal(err)
			}
			model := fileUploadResourceModel{Instance: types.StringValue("vm"), Source: types.StringValue(src),
				Destination: types.StringValue(tc.destination), Recursive: types.BoolValue(tc.directory), CreateParents: types.BoolValue(true)}
			if d := r.transferUpload(context.Background(), &model, false); d.HasError() {
				t.Fatal(d)
			}
			if client.opts.Destination != "vm:"+tc.want || client.opts.Parents != tc.parents ||
				model.ResolvedDestination.ValueString() != tc.want || client.paths["/srv/shared/payload"] != "unrelated" {
				t.Fatalf("unexpected transfer: %+v, owned %s, paths %v", client.opts, model.ResolvedDestination, client.paths)
			}
		})
	}
}

func TestUploadPhysicalDirectory(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux guest commands")
	}
	parent := t.TempDir()
	home := filepath.Join(parent, "guest home")
	if err := os.Mkdir(home, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(home, filepath.Join(home, "alias")); err != nil {
		t.Fatal(err)
	}
	// Execute only the provider's metadata probes, with a temporary guest home.
	r := &fileUploadResource{client: &testClient{execCapture: func(ctx context.Context, _ string, args []string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, args[0], args[1:]...)
		cmd.Dir = home
		return cmd.Output()
	}}}
	for _, tc := range []struct {
		name, destination, base, want string
	}{
		{"home through symlink", "alias/..", "guest home", ""},
		{"ancestor", "alias/../..", filepath.Base(parent), ""},
		{"absolute home", parent, "guest home", ""},
		{"sibling", "alias/..", "sibling", home + "/alias/../sibling"},
		{"child of home", home, "bundle", home + "/bundle"},
		{"missing parents", "new/child", "bundle", home + "/new/child"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := fileUploadResourceModel{Instance: types.StringValue("vm"), Directory: types.BoolValue(true),
				Destination: types.StringValue(tc.destination), Recursive: types.BoolValue(true)}
			_, err := r.resolveUploadDestination(context.Background(), &m, tc.base, false)
			if tc.want == "" {
				if err == nil || !strings.Contains(err.Error(), "refusing ownership") {
					t.Fatalf("expected ownership refusal, got %s, %v", m.ResolvedDestination, err)
				}
			} else if err != nil || m.ResolvedDestination.ValueString() != tc.want {
				t.Fatalf("got %s, %v, want %q", m.ResolvedDestination, err, tc.want)
			}
		})
	}
}

func TestUploadRechecksPhysicalDirectory(t *testing.T) {
	ctx := context.Background()
	const owned = "/shared/link/bundle"
	for _, physical := range []string{"/srv/guest user", "/srv", "/", "", "relative", "/safe\nextra"} {
		t.Run("physical="+physical, func(t *testing.T) {
			client := &uploadOwnershipClient{
				paths:    map[string]string{owned: "directory", owned + "/keep": "unrelated"},
				physical: map[string]string{owned: physical},
			}
			r := &fileUploadResource{client: client, commandTimeout: time.Second}
			s := resourceSchema(r)
			source := t.TempDir()
			state := tfsdk.State{Schema: s, Raw: resourceValue(s, map[string]any{
				"id": "vm:" + owned, "instance": "vm", "destination": owned, "resolved_destination": owned,
				"source": source, "directory": true, "recursive": true, "content_hash": "old",
			})}
			read := resource.ReadResponse{State: state}
			r.Read(ctx, resource.ReadRequest{State: state}, &read)
			if !read.Diagnostics.HasError() || !read.State.Raw.Equal(state.Raw) {
				t.Errorf("refresh accepted an unsafe directory: %v", read.Diagnostics)
			}
			plan := planUploadUpdate(t, state, map[string]any{"instance": "vm", "destination": owned, "source": source, "recursive": true})
			update := resource.UpdateResponse{State: state}
			r.Update(ctx, resource.UpdateRequest{State: state, Plan: plan}, &update)
			if !update.Diagnostics.HasError() || !update.State.Raw.Equal(state.Raw) || client.paths[owned+"/payload"] != "" {
				t.Errorf("update accepted an unsafe directory: %v", update.Diagnostics)
			}
			del := resource.DeleteResponse{State: state}
			r.Delete(ctx, resource.DeleteRequest{State: state}, &del)
			if !del.Diagnostics.HasError() || !del.State.Raw.Equal(state.Raw) || client.paths[owned+"/keep"] != "unrelated" {
				t.Errorf("destroy accepted an unsafe directory: %v", del.Diagnostics)
			}
		})
	}
}

func TestUploadRelativeDirectoryImportPreservesGuestPath(t *testing.T) {
	ctx := context.Background()
	// If link is a symlink, removing "link/.." can select a different tree.
	const relative = "link/../bundle"
	const owned = "/srv/guest user/" + relative
	client := &uploadOwnershipClient{paths: map[string]string{
		relative: "directory", owned: "directory", "/srv/guest user/bundle": "directory",
	}}
	r := &fileUploadResource{client: client}
	s := resourceSchema(r)
	imp := resource.ImportStateResponse{State: tfsdk.State{Schema: s, Raw: resourceValue(s, nil)}}
	r.ImportState(ctx, resource.ImportStateRequest{ID: "vm:" + relative}, &imp)
	if imp.Diagnostics.HasError() {
		t.Fatal(imp.Diagnostics)
	}
	read := resource.ReadResponse{State: imp.State}
	r.Read(ctx, resource.ReadRequest{State: imp.State}, &read)
	var model fileUploadResourceModel
	if len(read.Diagnostics) != 0 || read.State.Get(ctx, &model).HasError() || model.ResolvedDestination.ValueString() != owned {
		t.Fatalf("wrong import path: %v %v", model.ResolvedDestination, read.Diagnostics)
	}
	del := resource.DeleteResponse{State: read.State}
	r.Delete(ctx, resource.DeleteRequest{State: read.State}, &del)
	if len(del.Diagnostics) != 0 || client.paths[owned] != "" || client.paths["/srv/guest user/bundle"] != "directory" {
		t.Fatalf("removed the wrong directory: %v %v", client.paths, del.Diagnostics)
	}
}

func TestUploadPathKindAfterStartup(t *testing.T) {
	// Multipass 1.17.0 on Windows and 1.17.2 on Ubuntu wrote the spinner
	// directly before the guest output, without a final newline.
	const clearLine = "\x1b[2K\x1b[0A\x1b[0E"
	const spin = "\b/\b-\b\\\b|"
	for host, prefix := range map[string]string{
		"windows": clearLine + "Starting vm  " + strings.Repeat(spin, 21) + "\b/\b-\b\\\b" + clearLine,
		"ubuntu":  clearLine + "Starting vm  " + strings.Repeat(spin, 31) + "\b" + clearLine,
	} {
		for _, kind := range []string{"file", "directory", "missing"} {
			t.Run(host+"/"+kind, func(t *testing.T) {
				calls := 0
				c := &testClient{execCapture: func(context.Context, string, []string) ([]byte, error) {
					calls++
					return []byte(prefix + testUploadMarker + kind), nil
				}}
				r := &fileUploadResource{client: c}
				got, err := r.remotePathKind(context.Background(), "vm", "/shared/data")
				if err != nil || got != kind || calls != 1 {
					t.Fatalf("got %q, %v in %d calls", got, err, calls)
				}
			})
		}
	}
}

func TestUploadRefreshRetainsOwnershipOnInspectionFailure(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name      string
		directory bool
		output    string
		err       error
	}{
		{name: "file became directory", output: testUploadMarker + "directory"},
		{name: "directory became file", directory: true, output: testUploadMarker + "file"},
		{name: "unexpected output", output: testUploadMarker + "unknown"},
		{name: "missing marker", output: "missing"},
		{name: "empty result", output: testUploadMarker},
		{name: "duplicate marker", output: testUploadMarker + "file" + testUploadMarker + "missing"},
		{name: "trailing output", output: testUploadMarker + "missing\nextra"},
		{name: "guest unreachable", output: testUploadMarker + "missing", err: errors.New("connection failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &testClient{execCapture: func(_ context.Context, _ string, args []string) ([]byte, error) {
				if args[len(args)-1] != "/shared/owned" {
					t.Fatalf("unexpected inspection: %v", args)
				}
				return []byte(tc.output), tc.err
			}}
			r := &fileUploadResource{client: client}
			s := resourceSchema(r)
			state := tfsdk.State{Schema: s, Raw: resourceValue(s, map[string]any{
				"id": "vm:/shared", "instance": "vm", "destination": "/shared",
				"resolved_destination": "/shared/owned", "directory": tc.directory,
			})}
			read := resource.ReadResponse{State: state}
			r.Read(ctx, resource.ReadRequest{State: state}, &read)
			if !read.Diagnostics.HasError() || !read.State.Raw.Equal(state.Raw) {
				t.Fatalf("expected inspection error without ownership changes: %s %v", read.State.Raw, read.Diagnostics)
			}
		})
	}
}

func TestUploadRemotePathInspection(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("guest path inspection requires a POSIX shell")
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "shared directory"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &fileUploadResource{client: &testClient{execCapture: func(_ context.Context, _ string, args []string) ([]byte, error) {
		cmd := exec.Command(sh, args[1:]...)
		cmd.Dir = dir
		return cmd.Output()
	}}}
	ctx := context.Background()
	for dest, want := range map[string]string{
		"shared directory":              "directory",
		"file":                          "file",
		"missing":                       "missing",
		"shared directory/missing/file": "missing",
	} {
		if got, err := r.remotePathKind(ctx, "vm", dest); err != nil || got != want {
			t.Errorf("%s: got %q, %v, want %q", dest, got, err, want)
		}
	}
	if _, err := r.remotePathKind(ctx, "vm", "file/child"); err == nil {
		t.Error("non-directory parent reported as missing")
	}
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		parent := filepath.Join(dir, "shared directory")
		if err := os.Chmod(parent, 0o600); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(parent, 0o700)
		if _, err := r.remotePathKind(ctx, "vm", "shared directory/sub/child"); err == nil {
			t.Error("inaccessible parent reported as missing")
		}
	}
}

func TestUploadDirectoryRetainsRenamedRoot(t *testing.T) {
	c := &uploadOwnershipClient{paths: map[string]string{"/shared": "directory", "/shared/keep": "unrelated"}}
	r := &fileUploadResource{client: c}
	src := filepath.Join(t.TempDir(), "source-name")
	if err := os.Mkdir(src, 0700); err != nil {
		t.Fatal(err)
	}
	m := fileUploadResourceModel{Instance: types.StringValue("vm"), Source: types.StringValue(src), Destination: types.StringValue("/shared/renamed"), Recursive: types.BoolValue(true), CreateParents: types.BoolValue(true)}
	for i := 0; i < 2; i++ {
		if d := r.transferUpload(context.Background(), &m, false); d.HasError() {
			t.Fatal(d)
		}
	}
	want := map[string]string{"/shared": "directory", "/shared/keep": "unrelated", "/shared/renamed": "directory", "/shared/renamed/payload": "uploaded"}
	if !reflect.DeepEqual(c.paths, want) {
		t.Fatal(c.paths)
	}
}

type interruptedUploadClient struct {
	*uploadOwnershipClient
	interrupt         func(context.Context)
	cleanupErr        error
	cleanupContextErr error
	cleanupDeadline   time.Time
}

func (c *interruptedUploadClient) Transfer(ctx context.Context, opts multipasscli.TransferOptions) error {
	if err := c.uploadOwnershipClient.Transfer(ctx, opts); err != nil {
		return err
	}
	c.interrupt(ctx)
	return ctx.Err()
}

func (c *interruptedUploadClient) Exec(ctx context.Context, instance string, args []string) error {
	c.cleanupContextErr = ctx.Err()
	c.cleanupDeadline, _ = ctx.Deadline()
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.cleanupErr != nil {
		return c.cleanupErr
	}
	return c.uploadOwnershipClient.Exec(ctx, instance, args)
}

func TestUploadCleansStagingAfterInterruption(t *testing.T) {
	for _, kind := range []string{"cancel", "timeout", "cleanup failure"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			interrupt := func(context.Context) { cancel() }
			if kind == "timeout" {
				cancel()
				ctx, cancel = context.WithTimeout(context.Background(), 10*time.Millisecond)
				interrupt = func(ctx context.Context) { <-ctx.Done() }
			}
			defer cancel()
			c := &interruptedUploadClient{
				uploadOwnershipClient: &uploadOwnershipClient{paths: map[string]string{"/owned": "directory", "/owned/keep": "previous"}},
				interrupt:             interrupt,
			}
			if kind == "cleanup failure" {
				c.cleanupErr = errors.New("guest unavailable")
			}
			r := &fileUploadResource{client: c}
			m := fileUploadResourceModel{Instance: types.StringValue("vm"), Source: types.StringValue(t.TempDir()), Destination: types.StringValue("/owned"), ResolvedDestination: types.StringValue("/owned"), Directory: types.BoolValue(true), Recursive: types.BoolValue(true)}
			before := time.Now()
			d := r.transferUpload(ctx, &m, false)
			if !d.HasError() || d[0].Detail() != ctx.Err().Error() {
				t.Fatalf("original transfer error lost: %v", d)
			}
			if c.cleanupContextErr != nil || !c.cleanupDeadline.After(before) || c.cleanupDeadline.After(time.Now().Add(30*time.Second)) {
				t.Fatalf("cleanup context: err=%v deadline=%v", c.cleanupContextErr, c.cleanupDeadline)
			}
			if c.cleanupErr == nil {
				want := map[string]string{"/owned": "directory", "/owned/keep": "previous"}
				if !reflect.DeepEqual(c.paths, want) || d.WarningsCount() != 0 {
					t.Fatalf("staging not cleaned: %v %v", c.paths, d)
				}
			} else if d.WarningsCount() != 1 || !strings.Contains(d[1].Detail(), c.cleanupErr.Error()) {
				t.Fatalf("cleanup failure not reported: %v", d)
			}
		})
	}
}
