package provider

import (
	"context"
	"errors"
	"fmt"
	"os"
	guestpath "path"
	"path/filepath"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	stringvalidator "github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/boolplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/todoroff/terraform-provider-multipass/internal/multipasscli"
)

var (
	_ resource.Resource                = (*fileUploadResource)(nil)
	_ resource.ResourceWithConfigure   = (*fileUploadResource)(nil)
	_ resource.ResourceWithModifyPlan  = (*fileUploadResource)(nil)
	_ resource.ResourceWithImportState = (*fileUploadResource)(nil)
)

// NewFileUploadResource registers the upload resource with the provider.
func NewFileUploadResource() resource.Resource {
	return &fileUploadResource{}
}

type fileUploadResource struct {
	client         multipasscli.Client
	commandTimeout time.Duration
}

type fileUploadResourceModel struct {
	ID                  types.String   `tfsdk:"id"`
	Instance            types.String   `tfsdk:"instance"`
	Destination         types.String   `tfsdk:"destination"`
	ResolvedDestination types.String   `tfsdk:"resolved_destination"`
	Directory           types.Bool     `tfsdk:"directory"`
	Source              types.String   `tfsdk:"source"`
	Content             types.String   `tfsdk:"content"`
	Recursive           types.Bool     `tfsdk:"recursive"`
	CreateParents       types.Bool     `tfsdk:"create_parents"`
	ContentHash         types.String   `tfsdk:"content_hash"`
	Timeouts            timeouts.Value `tfsdk:"timeouts"`
}

func (r *fileUploadResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_file_upload"
}

func (r *fileUploadResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	oneOf := []path.Expression{
		path.MatchRelative().AtParent().AtName("source"),
		path.MatchRelative().AtParent().AtName("content"),
	}

	resp.Schema = schema.Schema{
		Description: "Uploads local files, inline content, or directories to Multipass instances via `multipass transfer`.",
		Attributes: map[string]schema.Attribute{
			"resolved_destination": schema.StringAttribute{
				Computed:      true,
				Description:   "Exact remote path owned by this upload, including the child name when destination is a directory. Unset while legacy ownership is unknown.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseNonNullStateForUnknown()},
			},
			"directory": schema.BoolAttribute{
				Computed:      true,
				Description:   "Whether the owned payload is a directory. File deletion is never recursive.",
				PlanModifiers: []planmodifier.Bool{boolplanmodifier.UseNonNullStateForUnknown()},
			},
			"id": schema.StringAttribute{
				Computed:            true,
				Description:         "Canonical identifier in the form `<instance>:<destination>`.",
				MarkdownDescription: "Canonical identifier in the form `<instance>:<destination>`.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"instance": schema.StringAttribute{
				Required:            true,
				Description:         "Target instance name.",
				MarkdownDescription: "Target Multipass instance name that must already exist.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"destination": schema.StringAttribute{
				Required:            true,
				Description:         "Absolute or relative path inside the instance (e.g. `/home/ubuntu/setup.sh`).",
				MarkdownDescription: "Absolute or relative path inside the instance where the file or directory will be written.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"source": schema.StringAttribute{
				Optional:            true,
				Description:         "Local path to the file or directory that should be uploaded.",
				MarkdownDescription: "Local path to the file or directory that should be uploaded. Conflicts with `content`.",
				Validators: []validator.String{
					stringvalidator.ExactlyOneOf(oneOf...),
				},
			},
			"content": schema.StringAttribute{
				Optional:            true,
				Sensitive:           true,
				Description:         "Inline file content to upload.",
				MarkdownDescription: "Inline file content to upload. Conflicts with `source`.",
				Validators: []validator.String{
					stringvalidator.ExactlyOneOf(oneOf...),
				},
			},
			"recursive": schema.BoolAttribute{
				Optional:            true,
				Computed:            true,
				Default:             booldefault.StaticBool(false),
				Description:         "Whether to copy directories recursively (maps to `multipass transfer --recursive`).",
				MarkdownDescription: "Whether to copy directories recursively (maps to `multipass transfer --recursive`).",
			},
			"create_parents": schema.BoolAttribute{
				Optional:            true,
				Computed:            true,
				Default:             booldefault.StaticBool(true),
				Description:         "Create destination parent directories as needed (maps to `multipass transfer --parents`).",
				MarkdownDescription: "Create destination parent directories as needed (maps to `multipass transfer --parents`).",
			},
			"content_hash": schema.StringAttribute{
				Computed:            true,
				Description:         "SHA256 hash of the payload sent to the instance. Changes trigger updates.",
				MarkdownDescription: "SHA256 hash of the payload sent to the instance. Changes trigger updates.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
		},
		Blocks: map[string]schema.Block{
			"timeouts": timeouts.Block(ctx, timeouts.Opts{
				Create: true,
				Update: true,
			}),
		},
	}
}

func (r *fileUploadResource) Configure(_ context.Context, req resource.ConfigureRequest, _ *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}

	data := req.ProviderData.(providerData)
	r.client = data.client
	r.commandTimeout = data.commandTimeout
}

func (r *fileUploadResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}

	var plan fileUploadResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if plan.Source.IsUnknown() || plan.Content.IsUnknown() || plan.Recursive.IsUnknown() {
		// Upstream resources can supply file inputs during apply. Explicitly
		// clear any hash copied from prior state by UseStateForUnknown.
		plan.ContentHash = types.StringUnknown()
	} else {
		hashValue, diags := r.computeHash(&plan)
		resp.Diagnostics.Append(diags...)
		if resp.Diagnostics.HasError() {
			return
		}
		plan.ContentHash = types.StringValue(hashValue)
	}

	if !req.State.Raw.IsNull() {
		var state fileUploadResourceModel
		resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
		if resp.Diagnostics.HasError() {
			return
		}
		// A local edit can be the first change in the plan. The framework
		// hasn't marked ownership deferred during refresh as unknown yet.
		if !plan.ContentHash.Equal(state.ContentHash) || !req.Plan.Raw.Equal(req.State.Raw) {
			// A skipped or deferred refresh can leave the guessed child in the plan.
			if state.repairLegacyDirectoryImport() {
				plan.ResolvedDestination, plan.Directory = state.ResolvedDestination, state.Directory
			}
			// Relative directories and imports acquire an absolute guest path.
			if !hasStringValue(state.ResolvedDestination) || needsAbsoluteUploadPath(&state) {
				plan.ResolvedDestination = types.StringUnknown()
			}
			if state.Directory.IsNull() {
				plan.Directory = types.BoolUnknown()
			}
		}
	}
	resp.Diagnostics.Append(resp.Plan.Set(ctx, &plan)...)
}

func (r *fileUploadResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	if r.client == nil {
		resp.Diagnostics.AddError("Client not configured", "The provider Multipass client was not configured.")
		return
	}

	var plan fileUploadResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	createTimeout, diags := plan.Timeouts.Create(ctx, r.commandTimeout)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, createTimeout)
	defer cancel()

	hashValue, diags := r.computeHash(&plan)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	resp.Diagnostics.Append(r.transferUpload(ctx, &plan, false)...)
	if resp.Diagnostics.HasError() {
		return
	}

	plan.ID = types.StringValue(fmt.Sprintf("%s:%s", plan.Instance.ValueString(), plan.Destination.ValueString()))
	plan.ContentHash = types.StringValue(hashValue)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *fileUploadResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	if r.client == nil {
		resp.Diagnostics.AddError("Client not configured", "The provider Multipass client was not configured.")
		return
	}

	var state fileUploadResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if state.Instance.IsNull() || state.Instance.ValueString() == "" {
		resp.State.RemoveResource(ctx)
		return
	}

	// Once the upload is missing, any new occupant is unowned. Keep the
	// pending state so destroy can proceed and Update can check before writing.
	if pendingUploadRestoration(&state) {
		return
	}

	if importedUpload(&state) && ambiguousRelativeUpload(&state) {
		resp.Diagnostics.AddWarning("Relative upload import is ambiguous", fmt.Sprintf("The old import of %q could refer to a mounted working directory or the guest home. Destroy will retain both locations. Inspect the guest and choose an absolute destination before updating an existing path.", state.Destination.ValueString()))
		resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
		return
	}

	instance, err := r.client.GetInstance(ctx, state.Instance.ValueString())
	if err != nil {
		if errors.Is(err, multipasscli.ErrNotFound) {
			recordMissingUpload(ctx, &state, resp)
			return
		}
		resp.Diagnostics.AddError("Failed to verify instance", err.Error())
		return
	}

	if legacyRecursiveUpload(&state) {
		upgradeLegacyUploadHash(&state)
		resp.Diagnostics.AddWarning("Legacy upload ownership is unknown", "This upload remains usable without re-import. Until a successful update records its exact destination, destroying it retains the remote files because the old state cannot identify the owned directory safely.")
	} else if ambiguousRelativeUpload(&state) {
		resp.Diagnostics.AddWarning("Relative upload directory is ambiguous", fmt.Sprintf("Older uploads could place %q in a mounted working directory or the guest home. Destroy will retain both locations. Check the guest and choose an absolute destination before updating an existing directory.", state.ResolvedDestination.ValueString()))
	} else if !strings.EqualFold(instance.State, "Running") {
		// Multipass exec can start an idle instance, even for a read-only check.
		if !hasStringValue(state.ResolvedDestination) || state.Directory.IsNull() || state.Directory.IsUnknown() {
			resp.Diagnostics.AddWarning("Upload ownership check deferred", fmt.Sprintf("Start instance %q and refresh again to verify which path belongs to this upload.", state.Instance.ValueString()))
		}
	} else {
		unverified := unverifiedLegacyFile(&state)
		if err := r.resolveLegacyUpload(ctx, &state); err != nil {
			if errors.Is(err, errUnknownLegacyDestination) {
				recordMissingUpload(ctx, &state, resp)
				return
			}
			resp.Diagnostics.AddError("Unknown upload ownership", err.Error())
			return
		}
		// The VM name and the configured destination can both survive replacement.
		// Check the exact uploaded child, which may have disappeared independently.
		dest := state.ResolvedDestination.ValueString()
		kind, err := r.remotePathKind(ctx, state.Instance.ValueString(), dest)
		if err != nil {
			resp.Diagnostics.AddError("Failed to inspect owned path", fmt.Sprintf("Could not check %q on instance %q. %v", dest, state.Instance.ValueString(), err))
			return
		}
		if unverified && kind != "missing" {
			resp.Diagnostics.AddWarning("Legacy upload destination occupied", fmt.Sprintf("The path %q appeared after the original destination went missing. The upload cannot claim it. Inspect the guest and move the conflicting path aside or choose a new destination.", dest))
			return
		}
		if kind == "missing" {
			recordMissingUpload(ctx, &state, resp)
			return
		}
		if state.Directory.ValueBool() != (kind == "directory") {
			resp.Diagnostics.AddError("Destination type changed", fmt.Sprintf("The owned path %q is now a %s. Inspect the guest and restore the expected type or remove the conflicting path before retrying.", dest, kind))
			return
		}
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// Schedule an update at the exact recorded path, even if the VM itself is
// being recreated. A fresh create could select a different child after a
// source rename. An import has no payload to restore.
func recordMissingUpload(ctx context.Context, state *fileUploadResourceModel, resp *resource.ReadResponse) {
	if importedUpload(state) || legacyRecursiveUpload(state) {
		resp.State.RemoveResource(ctx)
		return
	}
	if !hasStringValue(state.ResolvedDestination) {
		// Without the original destination (or VM), we cannot tell whether
		// a pre-2.2 file transfer wrote to this path or a child of it.
		resp.Diagnostics.AddWarning("Legacy upload destination is unknown", errUnknownLegacyDestination.Error())
		state.Directory = types.BoolValue(false)
	} else {
		state.ContentHash = types.StringNull()
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

// A 2.1 file upload starts with neither field. Once we have seen its
// destination disappear, remember the file type but leave the path unset.
// A later refresh must not adopt a new occupant at either possible path.
func unverifiedLegacyFile(state *fileUploadResourceModel) bool {
	return !hasStringValue(state.ResolvedDestination) && state.Directory.Equal(types.BoolValue(false)) && !importedUpload(state)
}

// A cleared hash on a recorded upload reserves the path for restoration only.
// Imports also lack a hash, but have no configured payload.
func pendingUploadRestoration(state *fileUploadResourceModel) bool {
	return state.ContentHash.IsNull() && hasStringValue(state.ResolvedDestination) && !importedUpload(state)
}

func (r *fileUploadResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	if r.client == nil {
		resp.Diagnostics.AddError("Client not configured", "The provider Multipass client was not configured.")
		return
	}

	var plan, state fileUploadResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	updateTimeout, diags := plan.Timeouts.Update(ctx, r.commandTimeout)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, updateTimeout)
	defer cancel()

	hashValue, diags := r.computeHash(&plan)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	// A stopped guest can defer ownership discovery until apply. Resolve
	// the previous payload before using any new source or inline content.
	state.repairLegacyDirectoryImport()
	requireMissing := pendingUploadRestoration(&state) || unverifiedLegacyFile(&state)
	var err error
	switch {
	case ambiguousRelativeUpload(&state):
		requireMissing = true
		// Pre-2.2 imports stored only the exact path in destination.
		if !hasStringValue(state.ResolvedDestination) {
			state.ResolvedDestination = state.Destination
		}
		_, err = r.resolveUploadDestination(ctx, &state, "", false)
	case !legacyRecursiveUpload(&state) && (!hasStringValue(state.ResolvedDestination) || state.Directory.IsNull()):
		err = r.resolveLegacyUpload(ctx, &state)
	}
	if err != nil {
		if errors.Is(err, errUnknownLegacyDestination) && !importedUpload(&state) {
			// A deferred refresh may discover the loss for the first time here.
			resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
		}
		resp.Diagnostics.AddError("Unknown upload ownership", err.Error())
		return
	}
	plan.ResolvedDestination, plan.Directory = state.ResolvedDestination, state.Directory
	resp.Diagnostics.Append(r.transferUpload(ctx, &plan, requireMissing)...)
	if resp.Diagnostics.HasError() {
		return
	}

	plan.ContentHash = types.StringValue(hashValue)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *fileUploadResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	if r.client == nil {
		resp.Diagnostics.AddError("Client not configured", "The provider Multipass client was not configured.")
		return
	}

	var state fileUploadResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	instance := state.Instance.ValueString()
	if (!hasStringValue(state.ResolvedDestination) && !importedUpload(&state)) || ambiguousRelativeUpload(&state) {
		resp.Diagnostics.AddWarning("Legacy upload files retained", fmt.Sprintf("Removed the upload from state without deleting remote files at %s:%s. The old state does not identify which path belongs to this upload. Inspect the guest before removing any retained files manually.", instance, state.Destination.ValueString()))
		return
	}
	if pendingUploadRestoration(&state) {
		return
	}
	if err := r.resolveLegacyUpload(ctx, &state); err != nil {
		if errors.Is(err, errUnknownLegacyDestination) && importedUpload(&state) {
			// A deferred import whose exact path is gone has nothing to delete.
			return
		}
		if r.uploadInstanceAbsent(ctx, instance) {
			return
		}
		resp.Diagnostics.AddError("Unknown upload ownership", err.Error())
		return
	}
	dest := state.ResolvedDestination.ValueString()
	if instance == "" || dest == "" {
		return
	}

	flags := "-f"
	if state.Directory.ValueBool() {
		flags = "-rf"
	}
	if err := r.client.Exec(ctx, instance, []string{"rm", flags, "--", dest}); err != nil && !r.uploadInstanceAbsent(ctx, instance) {
		resp.Diagnostics.AddError("Failed to remove remote path", err.Error())
	}
}

// A failed inspection or removal can mean a missing guest command. Only a
// fresh daemon listing can confirm there's no instance left to clean up.
func (r *fileUploadResource) uploadInstanceAbsent(ctx context.Context, instance string) bool {
	instances, err := r.client.ListInstances(ctx, true)
	if err != nil {
		return false
	}
	for _, vm := range instances {
		if vm.Name == instance {
			return false
		}
	}
	return true
}

func (r *fileUploadResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
	if resp.Diagnostics.HasError() {
		return
	}

	parts := strings.SplitN(req.ID, ":", 2)
	if len(parts) != 2 {
		resp.Diagnostics.AddError("Invalid import ID", "Expected `<instance>:<destination>`.")
		return
	}

	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("instance"), parts[0])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("destination"), parts[1])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("resolved_destination"), parts[1])...)
}

func (r *fileUploadResource) computeHash(model *fileUploadResourceModel) (string, diag.Diagnostics) {
	var diags diag.Diagnostics

	switch {
	case !model.Source.IsNull() && model.Source.ValueString() != "":
		hashValue, err := hashPath(model.Source.ValueString(), model.Recursive.ValueBool())
		if err != nil {
			diags.AddError("Failed to hash source", err.Error())
			return "", diags
		}
		return hashValue, diags
	case !model.Content.IsNull():
		value := model.Content.ValueString()
		return hashBytes([]byte(value)), diags
	default:
		diags.AddError("Missing file data", "Either `source` or `content` must be provided.")
		return "", diags
	}
}

// prepareLocalSource resolves the model into a form `multipass transfer` can
// consume. For file-based uploads it returns an absolute host path. For
// inline content it returns the bytes to pipe via stdin — avoiding a
// temporary file that snap-confined multipass installs cannot read.
func (r *fileUploadResource) prepareLocalSource(model *fileUploadResourceModel) (string, []byte, diag.Diagnostics) {
	var diags diag.Diagnostics

	if !model.Source.IsNull() && model.Source.ValueString() != "" {
		abs, err := filepath.Abs(model.Source.ValueString())
		if err != nil {
			diags.AddError("Invalid source path", err.Error())
			return "", nil, diags
		}
		info, err := os.Stat(abs)
		if err != nil {
			diags.AddError("Invalid source path", err.Error())
			return "", nil, diags
		}
		if info.IsDir() && !model.Recursive.ValueBool() {
			diags.AddError("Directory transfer requires recursion", "Set `recursive = true` when `source` is a directory.")
			return "", nil, diags
		}
		return abs, nil, diags
	}

	if !model.Content.IsNull() {
		return "", []byte(model.Content.ValueString()), diags
	}

	diags.AddError("Missing file data", "Either `source` or `content` must be provided.")
	return "", nil, diags
}

// Multipass exec can print startup progress on stdout before the guest runs.
// Mark only upload metadata. Paths are positional arguments to the fixed script.
func (r *fileUploadResource) uploadMetadata(ctx context.Context, instance, script string, args ...string) (string, error) {
	const marker = "\n__MULTIPASS_UPLOAD__="
	const header = "printf \"" + marker + "\" || exit 1\n"
	command := []string{"sh", "-c", header + script, "sh"}
	out, err := r.client.ExecCapture(ctx, instance, append(command, args...))
	if err != nil {
		return "", err
	}
	_, result, ok := strings.Cut(string(out), marker)
	if !ok || result == "" || strings.Contains(result, marker) {
		return "", errors.New("missing or ambiguous guest upload metadata")
	}
	return result, nil
}

func (r *fileUploadResource) remotePathKind(ctx context.Context, instance, dest string) (string, error) {
	// A negative existence test can also mean the guest user cannot search
	// an ancestor. Require access to the nearest existing parent before
	// reporting a missing path and relinquishing ownership on refresh.
	const inspect = `if [ -d "$1" ]; then
    printf directory
elif [ -e "$1" ] || [ -L "$1" ]; then
    printf file
else
    parent=$1
    while [ ! -e "$parent" ] && [ ! -L "$parent" ]; do
        case "$parent" in
            .|/) exit 1 ;;
            */*) parent=${parent%/*}; parent=${parent:-/} ;;
            *) parent=. ;;
        esac
    done
    [ -d "$parent" ] && [ -x "$parent" ] || exit 1
    printf missing
fi`
	kind, err := r.uploadMetadata(ctx, instance, inspect, dest)
	if err != nil {
		return "", err
	}
	switch kind {
	case "directory", "file", "missing":
		return kind, nil
	}
	return "", fmt.Errorf("unexpected remote path type %q", kind)
}

func legacyRecursiveUpload(model *fileUploadResourceModel) bool {
	return model.Recursive.ValueBool() && !hasStringValue(model.ResolvedDestination)
}

func importedUpload(model *fileUploadResourceModel) bool {
	return model.Source.IsNull() && model.Content.IsNull()
}

// Versions 2.2.0 through 2.3.1 appended the inline filename when refreshing
// a pre-2.2 import, but only after finding a directory at the imported path.
// Match their exact path.Join result and leave real transfers alone.
func (m *fileUploadResourceModel) repairLegacyDirectoryImport() bool {
	if !importedUpload(m) || !m.ContentHash.IsNull() || !m.Directory.Equal(types.BoolValue(false)) ||
		m.ResolvedDestination.ValueString() != guestpath.Join(m.Destination.ValueString(), "stream_output.dat") {
		return false
	}
	m.ResolvedDestination = m.Destination
	m.Directory = types.BoolValue(true)
	return true
}

// Ordinary file uploads always used the transfer directory. Directory merges
// and imports could use the mapped working directory in older releases.
func needsAbsoluteUploadPath(model *fileUploadResourceModel) bool {
	return !guestpath.IsAbs(model.ResolvedDestination.ValueString()) &&
		(model.Directory.IsNull() || model.Directory.ValueBool() || importedUpload(model))
}

func ambiguousRelativeUpload(model *fileUploadResourceModel) bool {
	if !hasStringValue(model.ResolvedDestination) {
		// Pre-2.2 imports have no resolved path.
		return importedUpload(model) && hasStringValue(model.Destination) && !guestpath.IsAbs(model.Destination.ValueString())
	}
	// A new import has a recorded path and a null type until the first guest check.
	return !model.Directory.IsNull() && needsAbsoluteUploadPath(model)
}

// Preserve the guest's interpretation of symlinks followed by "..".
func guestChildPath(parent, child string) string {
	return strings.TrimSuffix(parent, "/") + "/" + child
}

// Upgrade only an unchanged payload's hash; refresh must not hide pending edits.
func upgradeLegacyUploadHash(model *fileUploadResourceModel) {
	if !hasStringValue(model.Source) || !hasStringValue(model.ContentHash) {
		return
	}
	info, err := os.Stat(model.Source.ValueString())
	if err != nil || !info.IsDir() {
		return
	}
	current, err := hashDirectory(model.Source.ValueString())
	if err != nil || current == model.ContentHash.ValueString() {
		return
	}
	previous, err := hashDirectoryFormat(model.Source.ValueString(), true)
	if err == nil && previous == model.ContentHash.ValueString() {
		model.ContentHash = types.StringValue(current)
	}
}

var errUnknownLegacyDestination = errors.New("The destination disappeared before the provider could determine whether it was a file or a directory. If it was a directory, restore it and refresh again. If it was a file, check for conflicting files before explicitly replacing the upload.")

func (r *fileUploadResource) resolveLegacyUpload(ctx context.Context, model *fileUploadResourceModel) error {
	model.repairLegacyDirectoryImport()
	// Before 2.2, imports stored the exact path only in destination. No
	// transfer took place, so there is no child filename to append.
	if importedUpload(model) && !hasStringValue(model.ResolvedDestination) {
		model.ResolvedDestination = model.Destination
	}
	base := "stream_output.dat"
	if !hasStringValue(model.ResolvedDestination) {
		if hasStringValue(model.Source) {
			base = filepath.Base(model.Source.ValueString())
		}
	} else if model.Directory.IsNull() || model.Directory.IsUnknown() {
		kind, err := r.remotePathKind(ctx, model.Instance.ValueString(), model.ResolvedDestination.ValueString())
		if err != nil {
			return err
		}
		if kind == "missing" {
			return errUnknownLegacyDestination
		}
		model.Directory = types.BoolValue(kind == "directory")
	}
	_, err := r.resolveUploadDestination(ctx, model, base, true)
	return err
}

// Report whether the payload is a child of a directory we just inspected.
func (r *fileUploadResource) resolveUploadDestination(ctx context.Context, model *fileUploadResourceModel, base string, legacyFile bool) (parentExists bool, err error) {
	if !hasStringValue(model.ResolvedDestination) {
		dest := model.Destination.ValueString()
		if dest == "" {
			return false, fmt.Errorf("destination must be non-empty")
		}
		kind, err := r.remotePathKind(ctx, model.Instance.ValueString(), dest)
		if err != nil {
			return false, err
		}
		if legacyFile {
			// Once the destination has disappeared, only a directory lets
			// us identify a child without claiming a replacement file.
			unverified := unverifiedLegacyFile(model)
			model.Directory = types.BoolValue(false)
			if kind == "missing" || (unverified && kind != "directory") {
				return false, errUnknownLegacyDestination
			}
		}
		if kind == "directory" {
			dest = guestChildPath(dest, base)
			parentExists = true
		}
		model.ResolvedDestination = types.StringValue(dest)
	}
	dest := model.ResolvedDestination.ValueString()
	if clean := guestpath.Clean(dest); clean == "." || clean == "/" || clean == ".." {
		return false, fmt.Errorf("refusing ownership of broad destination %q", dest)
	}
	if model.Directory.ValueBool() || needsAbsoluteUploadPath(model) {
		absolute, err := r.checkedUploadPath(ctx, model.Instance.ValueString(), dest, model.Directory.ValueBool())
		if err != nil {
			return false, err
		}
		model.ResolvedDestination = types.StringValue(absolute)
	}
	return parentExists, nil
}

// Recheck recorded directories too: a symlink can change between applies.
// Keep the original guest path for transfer and deletion. The physical path
// is only for checking ownership, including when parents don't exist yet.
func (r *fileUploadResource) checkedUploadPath(ctx context.Context, instance, dest string, directory bool) (string, error) {
	script := "pwd -P"
	if directory {
		script += ` && realpath -m -- "$1"`
	}
	out, err := r.uploadMetadata(ctx, instance, script, dest)
	if err != nil {
		return "", fmt.Errorf("resolving guest upload path %q: %w", dest, err)
	}
	validPath := func(p string) bool {
		return guestpath.IsAbs(p) && !strings.ContainsAny(p, "\x00\r\n") && guestpath.Clean(p) == p
	}
	root, physical, hasPath := strings.Cut(strings.TrimSuffix(out, "\n"), "\n")
	root = strings.TrimSuffix(root, "\r")
	if !validPath(root) || hasPath != directory {
		return "", fmt.Errorf("invalid guest upload path response %q", out)
	}
	if !guestpath.IsAbs(dest) {
		dest = guestChildPath(root, dest)
	}
	if directory {
		physical = strings.TrimSuffix(physical, "\r")
		if !validPath(physical) {
			return "", fmt.Errorf("invalid physical upload directory %q", physical)
		}
	} else {
		physical = guestpath.Clean(dest)
	}
	if physical == "/" || physical == root || strings.HasPrefix(root, physical+"/") {
		return "", fmt.Errorf("refusing ownership of %q: the guest working directory and its ancestors are protected", dest)
	}
	return dest, nil
}

func (r *fileUploadResource) transferUpload(ctx context.Context, model *fileUploadResourceModel, requireMissing bool) (diags diag.Diagnostics) {
	src, content, d := r.prepareLocalSource(model)
	diags.Append(d...)
	if diags.HasError() {
		return
	}
	directory := false
	base := "stream_output.dat"
	if src != "" {
		info, err := os.Stat(src)
		if err != nil {
			diags.AddError("Invalid source", err.Error())
			return
		}
		directory = info.IsDir()
		base = filepath.Base(src)
	}
	if !model.Directory.IsNull() && !model.Directory.IsUnknown() && model.Directory.ValueBool() != directory {
		diags.AddError("Upload payload type changed", "Replace the upload resource when changing between a file and a directory.")
		return
	}
	model.Directory = types.BoolValue(directory)
	parentExists, err := r.resolveUploadDestination(ctx, model, base, false)
	if err != nil {
		diags.AddError("Invalid upload ownership", err.Error())
		return
	}
	dest := model.ResolvedDestination.ValueString()
	instance := model.Instance.ValueString()
	kind, err := r.remotePathKind(ctx, instance, dest)
	if err != nil {
		diags.AddError("Failed to inspect owned path", err.Error())
		return
	}
	if requireMissing && kind != "missing" {
		diags.AddError("Upload destination occupied", fmt.Sprintf("The prior state cannot confirm ownership of the %s at %q on instance %q. Inspect the guest and move the conflicting path aside or choose a different destination before retrying.", kind, dest, instance))
		return
	}
	if (directory && kind == "file") || (!directory && kind == "directory") {
		diags.AddError("Destination type changed", "The owned path has the wrong file type; refusing to overwrite it.")
		return
	}
	// Multipass --parents walks every component with lstat and rejects symlinks.
	// Keep the guest's interpretation of ".." and omit that walk for known parents.
	opts := multipasscli.TransferOptions{Destination: instance + ":" + dest, Recursive: directory, Parents: model.CreateParents.ValueBool() && !parentExists}
	if content != nil {
		opts.Stdin = content
	} else {
		opts.Sources = []string{src}
	}
	if requireMissing || directory && kind == "directory" {
		return r.stageUpload(ctx, instance, dest, opts, requireMissing)
	}
	if err := r.client.Transfer(ctx, opts); err != nil {
		diags.AddError("Failed to transfer file", err.Error())
		return
	}
	return
}
