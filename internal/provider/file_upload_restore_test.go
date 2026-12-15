package provider

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/todoroff/terraform-provider-multipass/internal/multipasscli"
)

// Run the actual guest commands on a Linux filesystem. Emulate only the
// transfer, including another writer winning the race before installation.
type localRestoreClient struct {
	*testClient
	destination string
	occupied    bool
}

func (c *localRestoreClient) Transfer(_ context.Context, opts multipasscli.TransferOptions) error {
	target := strings.TrimPrefix(opts.Destination, "vm:")
	if opts.Parents {
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			return err
		}
	}
	if opts.Recursive {
		if err := os.Mkdir(target, 0700); err != nil {
			return err
		}
		target = filepath.Join(target, "file")
	}
	if err := os.WriteFile(target, []byte("complete"), 0600); err != nil {
		return err
	}
	if c.occupied {
		if opts.Recursive {
			// A conventional rename could replace even an existing empty directory.
			return os.Mkdir(c.destination, 0700)
		}
		return os.WriteFile(c.destination, []byte("external"), 0600)
	}
	return nil
}

func TestUploadRestorationGuestInstall(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux guest commands")
	}
	for _, directory := range []bool{false, true} {
		for _, occupied := range []bool{false, true} {
			name := map[bool]string{true: "directory", false: "file"}[directory]
			if occupied {
				name += " occupied"
			}
			t.Run(name, func(t *testing.T) {
				parent := filepath.Join(t.TempDir(), "new folder")
				dest := filepath.Join(parent, "my upload")
				run := func(ctx context.Context, _ string, args []string) ([]byte, error) {
					return exec.CommandContext(ctx, args[0], args[1:]...).Output()
				}
				client := &localRestoreClient{testClient: &testClient{execCapture: run}, destination: dest, occupied: occupied}
				client.exec = func(ctx context.Context, instance string, args []string) error {
					_, err := run(ctx, instance, args)
					return err
				}
				m := fileUploadResourceModel{Instance: types.StringValue("vm"), ResolvedDestination: types.StringValue(dest),
					CreateParents: types.BoolValue(false), Recursive: types.BoolValue(directory)}
				if directory {
					m.Source = types.StringValue(t.TempDir())
				} else {
					m.Content = types.StringValue("complete")
				}
				r := &fileUploadResource{client: client}
				// create_parents=false must not create even the staging parent.
				if d := r.transferUpload(context.Background(), &m, true); !d.HasError() {
					t.Fatal("restoration created a missing parent")
				}
				m.CreateParents = types.BoolValue(true)
				d := r.transferUpload(context.Background(), &m, true)
				if _, err := exec.LookPath("python3"); err != nil && directory && !occupied {
					entries, err := os.ReadDir(parent)
					if err != nil || len(entries) != 0 || !d.HasError() || !strings.Contains(d.Errors()[0].Detail(), "Python 3") {
						t.Fatalf("unsafe fallback without python3: %v %v %v", entries, err, d)
					}
					return
				}
				if d.HasError() != occupied || d.WarningsCount() != 0 {
					t.Fatalf("unexpected install result: %v", d)
				}
				if entries, err := os.ReadDir(parent); err != nil || len(entries) != 1 || entries[0].Name() != "my upload" {
					t.Fatalf("unexpected parent contents: %v %v", entries, err)
				}
				if directory && occupied {
					if entries, err := os.ReadDir(dest); err != nil || len(entries) != 0 {
						t.Fatalf("changed existing directory: %v %v", entries, err)
					}
					return
				}
				if directory {
					dest = filepath.Join(dest, "file")
				}
				want := "complete"
				if occupied {
					want = "external"
				}
				if got, err := os.ReadFile(dest); err != nil || string(got) != want {
					t.Fatalf("got %q, want %q: %v", got, want, err)
				}
			})
		}
	}
}

type restoreUploadClient struct {
	*uploadOwnershipClient
	beforeWrite func()
	writeErr    error
}

func (c *restoreUploadClient) Transfer(ctx context.Context, opts multipasscli.TransferOptions) error {
	if c.beforeWrite != nil {
		c.beforeWrite()
	}
	if err := c.uploadOwnershipClient.Transfer(ctx, opts); err != nil {
		return err
	}
	// Multipass may have already created the target when a write fails.
	return c.writeErr
}

func TestUploadRestorationDuringTransfer(t *testing.T) {
	const dest = "/shared/app"
	for _, payload := range []string{"inline", "file", "directory"} {
		for _, event := range []string{"write failed", "file appeared", "directory appeared"} {
			t.Run(payload+"/"+event, func(t *testing.T) {
				ctx := context.Background()
				client := &restoreUploadClient{uploadOwnershipClient: &uploadOwnershipClient{
					paths: map[string]string{"/shared": "directory", "/shared/keep": "unrelated"},
				}}
				r := &fileUploadResource{client: client, commandTimeout: time.Second}
				s := resourceSchema(r)
				values := map[string]any{
					"id": "vm:" + dest, "instance": "vm", "destination": dest, "resolved_destination": dest,
					"recursive": payload == "directory", "directory": payload == "directory", "create_parents": true,
				}
				switch payload {
				case "inline":
					values["content"] = "uploaded"
				case "file":
					src := filepath.Join(t.TempDir(), "local.txt")
					if err := os.WriteFile(src, []byte("uploaded"), 0600); err != nil {
						t.Fatal(err)
					}
					values["source"] = src
				case "directory":
					values["source"] = t.TempDir()
				}
				// A prior refresh has cleared the hash for the missing destination.
				state := tfsdk.State{Schema: s, Raw: resourceValue(s, values)}
				for _, k := range []string{"id", "resolved_destination", "directory"} {
					delete(values, k)
				}
				plan := planUploadUpdate(t, state, values)
				want := map[string]string{"/shared": "directory", "/shared/keep": "unrelated"}
				if event == "write failed" {
					client.writeErr = errors.New("interrupted write")
				} else {
					// The initial probe already saw the path missing.
					want[dest] = "external"
					if event == "directory appeared" {
						want[dest], want[dest+"/keep"] = "directory", "external"
					}
					client.beforeWrite = func() {
						for k, v := range want {
							client.paths[k] = v
						}
					}
				}
				resp := resource.UpdateResponse{State: state}
				r.Update(ctx, resource.UpdateRequest{State: state, Plan: plan}, &resp)
				if !resp.Diagnostics.HasError() || !resp.State.Raw.Equal(state.Raw) || !reflect.DeepEqual(client.paths, want) {
					t.Fatalf("restore wrote to the destination or left staging behind: %v %v", client.paths, resp.Diagnostics)
				}
				if client.writeErr == nil {
					if resp.Diagnostics.Errors()[0].Summary() != "Upload destination occupied" {
						t.Fatalf("unexpected conflict diagnostic: %v", resp.Diagnostics)
					}
					return
				}
				if resp.Diagnostics.Errors()[0].Detail() != client.writeErr.Error() {
					t.Fatalf("lost original transfer error: %v", resp.Diagnostics)
				}
				client.writeErr = nil
				retry := resource.UpdateResponse{State: resp.State}
				r.Update(ctx, resource.UpdateRequest{State: resp.State, Plan: plan}, &retry)
				want[dest] = "uploaded"
				if payload == "directory" {
					want[dest], want[dest+"/payload"] = "directory", "uploaded"
				}
				if retry.Diagnostics.HasError() || !reflect.DeepEqual(client.paths, want) {
					t.Fatalf("retry failed: %v %v", client.paths, retry.Diagnostics)
				}
				if next := planUploadUpdate(t, retry.State, values); !next.Raw.Equal(retry.State.Raw) {
					t.Fatalf("unexpected second restoration: %s", next.Raw)
				}
			})
		}
	}
}
