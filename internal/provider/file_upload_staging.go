package provider

import (
	"context"
	"fmt"
	guestpath "path"
	"regexp"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/todoroff/terraform-provider-multipass/internal/multipasscli"
)

var uploadStageSuffix = regexp.MustCompile(`^[a-zA-Z0-9]{10}$`)

// A directory cannot be hard-linked. Use the kernel's no-replace operation
// directly: some versions of mv -n fall back to checking before renaming.
const restoreDirectory = `import ctypes, os, sys
AT_FDCWD, RENAME_NOREPLACE = -100, 1
libc = ctypes.CDLL(None, use_errno=True)
src, dst = map(os.fsencode, sys.argv[1:])
if libc.renameat2(AT_FDCWD, src, AT_FDCWD, dst, RENAME_NOREPLACE):
    sys.exit(os.strerror(ctypes.get_errno()))`

func (r *fileUploadResource) stageUpload(ctx context.Context, instance, dest string, opts multipasscli.TransferOptions, requireMissing bool) (diags diag.Diagnostics) {
	prefix := "/tmp/multipass-upload."
	if requireMissing {
		// Stage on the destination filesystem. Split preserves symlinks and "..".
		parent, _ := guestpath.Split(strings.TrimRight(dest, "/"))
		if opts.Parents && parent != "" && parent != "/" {
			if err := r.client.Exec(ctx, instance, []string{"mkdir", "-p", "--", parent}); err != nil {
				diags.AddError("Failed to create upload parent", err.Error())
				return
			}
		}
		prefix = parent + ".multipass-upload."
	}
	out, err := r.client.ExecCapture(ctx, instance, []string{"mktemp", "-d", "--", prefix + "XXXXXXXXXX"})
	if err != nil {
		diags.AddError("Failed to stage upload", err.Error())
		return
	}
	stage := strings.TrimSuffix(strings.TrimSuffix(string(out), "\n"), "\r")
	suffix, ok := strings.CutPrefix(stage, prefix)
	if !ok || !uploadStageSuffix.MatchString(suffix) {
		diags.AddError("Invalid upload staging path", stage)
		return
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := r.client.Exec(cleanupCtx, instance, []string{"rm", "-rf", "--", stage}); err != nil {
			diags.AddWarning("Failed to clean upload staging", fmt.Sprintf("Remove %q after checking the transfer: %v", stage, err))
		}
	}()

	payload := stage + "/payload"
	opts.Destination, opts.Parents = instance+":"+payload, false
	if err := r.client.Transfer(ctx, opts); err != nil {
		diags.AddError("Failed to transfer file", err.Error())
		return
	}

	// Only existing owned directories may be merged. For restores the final
	// operation must refuse any occupant, even one created during transfer.
	install := []string{"cp", "-a", "--", payload + "/.", dest}
	if requireMissing {
		install = []string{"ln", "-T", "--", payload, dest}
		if opts.Recursive {
			install = []string{"python3", "-I", "-c", restoreDirectory, payload, dest}
		}
	}
	if err := r.client.Exec(ctx, instance, install); err != nil {
		if requireMissing {
			if kind, checkErr := r.remotePathKind(ctx, instance, dest); checkErr == nil && kind != "missing" {
				diags.AddError("Upload destination occupied", fmt.Sprintf("The path %q on instance %q became occupied during restoration. Inspect it before retrying. %v", dest, instance, err))
				return
			}
			requirement := "File restoration requires ln -T and hard link support."
			if opts.Recursive {
				requirement = "Directory restoration requires Python 3 with ctypes and Linux renameat2 with RENAME_NOREPLACE support."
			}
			diags.AddError("Failed to restore upload", fmt.Sprintf("Could not install %q on instance %q. %s %v", dest, instance, requirement, err))
			return
		}
		diags.AddError("Failed to install upload", err.Error())
	}
	return
}
