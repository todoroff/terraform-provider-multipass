package provider

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/mapplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/todoroff/terraform-provider-multipass/internal/multipasscli"
)

var (
	_ resource.Resource                = (*fileDownloadResource)(nil)
	_ resource.ResourceWithConfigure   = (*fileDownloadResource)(nil)
	_ resource.ResourceWithImportState = (*fileDownloadResource)(nil)
	_ resource.ResourceWithModifyPlan  = (*fileDownloadResource)(nil)
)

// NewFileDownloadResource registers the download resource with the provider.
func NewFileDownloadResource() resource.Resource {
	return &fileDownloadResource{}
}

type fileDownloadResource struct {
	client         multipasscli.Client
	hostOS         string
	commandTimeout time.Duration
}

type fileDownloadResourceModel struct {
	ID                  types.String   `tfsdk:"id"`
	Instance            types.String   `tfsdk:"instance"`
	Source              types.String   `tfsdk:"source"`
	Destination         types.String   `tfsdk:"destination"`
	ResolvedDestination types.String   `tfsdk:"resolved_destination"`
	Recursive           types.Bool     `tfsdk:"recursive"`
	CreateParents       types.Bool     `tfsdk:"create_parents"`
	Overwrite           types.Bool     `tfsdk:"overwrite"`
	Triggers            types.Map      `tfsdk:"triggers"`
	ContentHash         types.String   `tfsdk:"content_hash"`
	Timeouts            timeouts.Value `tfsdk:"timeouts"`
}

func (r *fileDownloadResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_file_download"
}

func (r *fileDownloadResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Downloads files or directories from Multipass instances to the host using `multipass transfer`.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:            true,
				Description:         "Identifier in the form `<instance>:<source>-><destination>`.",
				MarkdownDescription: "Identifier in the form `<instance>:<source>-><destination>`.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"instance": schema.StringAttribute{
				Required:            true,
				Description:         "Multipass instance to read from.",
				MarkdownDescription: "Multipass instance to read from.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"source": schema.StringAttribute{
				Required:            true,
				Description:         "Path inside the instance to download.",
				MarkdownDescription: "Path inside the instance to download.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"destination": schema.StringAttribute{
				Required:            true,
				Description:         "Local path where the file or directory should be written.",
				MarkdownDescription: "Local path where the file or directory should be written.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"recursive": schema.BoolAttribute{
				Optional:            true,
				Computed:            true,
				Default:             booldefault.StaticBool(false),
				Description:         "Set true when downloading directories (maps to `multipass transfer --recursive`).",
				MarkdownDescription: "Set true when downloading directories (maps to `multipass transfer --recursive`).",
			},
			"resolved_destination": schema.StringAttribute{
				Computed:    true,
				Description: "Absolute local path owned by this resource. For a file downloaded into a directory, this includes the source filename.",
			},
			"create_parents": schema.BoolAttribute{
				Optional:            true,
				Computed:            true,
				Default:             booldefault.StaticBool(true),
				Description:         "Create local parent directories as needed.",
				MarkdownDescription: "Create local parent directories as needed.",
			},
			"overwrite": schema.BoolAttribute{
				Optional:            true,
				Computed:            true,
				Default:             booldefault.StaticBool(true),
				Description:         "Whether to overwrite existing files/directories at the destination.",
				MarkdownDescription: "Whether to overwrite existing files/directories at the destination.",
			},
			"triggers": schema.MapAttribute{
				Optional:            true,
				ElementType:         types.StringType,
				Description:         "Map of arbitrary values that, when changed, force the download to re-run (similar to `null_resource.triggers`).",
				MarkdownDescription: "Map of arbitrary values that, when changed, force the download to re-run (similar to `null_resource.triggers`).",
				PlanModifiers: []planmodifier.Map{
					mapplanmodifier.RequiresReplace(),
				},
			},
			"content_hash": schema.StringAttribute{
				Computed:            true,
				Description:         "SHA256 hash of the downloaded payload.",
				MarkdownDescription: "SHA256 hash of the downloaded payload.",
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

func (r *fileDownloadResource) Configure(_ context.Context, req resource.ConfigureRequest, _ *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}

	data := req.ProviderData.(providerData)
	r.client = data.client
	r.hostOS = data.hostOS
	r.commandTimeout = data.commandTimeout
}

// Changing transfer options must not rewrite a protected download. Keep its
// computed values known at plan time too, so downstream triggers stay stable.
func (plan *fileDownloadResourceModel) retainProtectedDownload(state fileDownloadResourceModel) bool {
	if !plan.Overwrite.Equal(types.BoolValue(false)) || !plan.Recursive.Equal(state.Recursive) ||
		!plan.Instance.Equal(state.Instance) || !plan.Source.Equal(state.Source) ||
		!plan.Destination.Equal(state.Destination) || !plan.Triggers.Equal(state.Triggers) {
		return false
	}
	plan.ContentHash = state.ContentHash
	plan.ResolvedDestination = state.ResolvedDestination
	return true
}

func (r *fileDownloadResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return
	}
	var plan, state fileDownloadResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if !resp.Diagnostics.HasError() && plan.retainProtectedDownload(state) {
		resp.Diagnostics.Append(resp.Plan.Set(ctx, &plan)...)
	}
}

func (r *fileDownloadResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	if r.client == nil {
		resp.Diagnostics.AddError("Client not configured", "The provider Multipass client was not configured.")
		return
	}

	var plan fileDownloadResourceModel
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

	resp.Diagnostics.Append(r.downloadAndWrite(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	plan.ID = types.StringValue(fmt.Sprintf("%s:%s->%s", plan.Instance.ValueString(), plan.Source.ValueString(), plan.Destination.ValueString()))

	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *fileDownloadResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state fileDownloadResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if state.Instance.IsNull() || state.Instance.ValueString() == "" {
		resp.State.RemoveResource(ctx)
		return
	}

	// The local download remains managed even if its source VM has gone away.
	dest, err := downloadedPath(&state)
	if err != nil {
		resp.Diagnostics.AddError("Invalid destination", err.Error())
		return
	}
	if err := checkDownloadType(dest, state.Recursive.ValueBool()); os.IsNotExist(err) {
		resp.Diagnostics.AddWarning("Destination missing", "Local destination is missing; resource will be recreated on next apply.")
		resp.State.RemoveResource(ctx)
		return
	} else if err != nil {
		resp.Diagnostics.AddError("Failed to inspect destination", err.Error())
		return
	}
	state.ResolvedDestination = types.StringValue(dest)

	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *fileDownloadResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	if r.client == nil {
		resp.Diagnostics.AddError("Client not configured", "The provider Multipass client was not configured.")
		return
	}

	var plan, state fileDownloadResourceModel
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
	if plan.retainProtectedDownload(state) {
		// The saved plan promises the previous hash. A new download may differ.
		dest, err := downloadedPath(&state)
		if err != nil {
			resp.Diagnostics.AddError("Invalid destination", err.Error())
			return
		}
		if err := checkDownloadType(dest, state.Recursive.ValueBool()); os.IsNotExist(err) {
			resp.Diagnostics.AddError("Protected download missing", fmt.Sprintf("The local download at %q is missing. Run Terraform plan again to schedule a fresh download.", dest))
			return
		} else if err != nil {
			resp.Diagnostics.AddError("Failed to inspect destination", err.Error())
			return
		}
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, updateTimeout)
	defer cancel()

	resp.Diagnostics.Append(r.downloadAndWrite(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *fileDownloadResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state fileDownloadResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if state.Destination.ValueString() == "" {
		return
	}
	dest, err := downloadedPath(&state)
	if err != nil {
		resp.Diagnostics.AddError("Invalid destination", err.Error())
		return
	}
	if state.Recursive.ValueBool() {
		if err := validateDownloadDirectory(dest); err != nil {
			resp.Diagnostics.AddError("Unsafe recursive destination", err.Error())
			return
		}
		err = os.RemoveAll(dest)
	} else {
		// A file destination must never recursively remove a directory, even
		// if an external process has replaced the downloaded file with one.
		err = os.Remove(dest)
	}
	if err != nil && !os.IsNotExist(err) {
		resp.Diagnostics.AddError("Failed to remove destination", err.Error())
	}
}

func downloadedPath(model *fileDownloadResourceModel) (string, error) {
	if hasStringValue(model.ResolvedDestination) {
		return model.ResolvedDestination.ValueString(), nil
	}
	// Older states do not record the resolved path. Match the file-writing
	// behavior when interpreting their configured destination.
	if model.Destination.ValueString() == "" {
		return "", fmt.Errorf("destination must be non-empty")
	}
	dest, err := filepath.Abs(model.Destination.ValueString())
	if err != nil {
		return "", err
	}
	if !model.Recursive.ValueBool() {
		if info, err := os.Stat(dest); err == nil && info.IsDir() {
			dest = filepath.Join(dest, path.Base(model.Source.ValueString()))
		}
	}
	return dest, nil
}

// A replacement at the recorded path cannot inherit the download's hash if
// its type differs. Let the caller handle a genuinely missing path separately.
func checkDownloadType(dest string, recursive bool) error {
	info, err := os.Stat(dest)
	if err != nil {
		return err
	}
	if recursive && info.IsDir() || !recursive && info.Mode().IsRegular() {
		return nil
	}
	expected := "a regular file"
	if recursive {
		expected = "a directory"
	}
	return fmt.Errorf("the local download at %q changed type. Expected %s. Restore the original download or move the replacement aside and run Terraform plan again", dest, expected)
}

func (r *fileDownloadResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resp.Diagnostics.AddError("Unsupported import", "multipass_file_download resources cannot be imported.")
}

func (r *fileDownloadResource) downloadAndWrite(ctx context.Context, model *fileDownloadResourceModel) diag.Diagnostics {
	var diags diag.Diagnostics

	if model.Destination.ValueString() == "" {
		diags.AddError("Invalid destination", "Destination must be non-empty")
		return diags
	}
	dest, err := filepath.Abs(model.Destination.ValueString())
	if err != nil {
		diags.AddError("Invalid destination", err.Error())
		return diags
	}

	if model.Recursive.ValueBool() {
		if err := validateDownloadDirectory(dest); err != nil {
			diags.AddError("Unsafe recursive destination", err.Error())
			return diags
		}
	}

	if r.hostOS == "windows" {
		return r.downloadWithTar(ctx, model, dest)
	}
	return r.downloadDirect(ctx, model, dest)
}

func (r *fileDownloadResource) downloadDirect(ctx context.Context, model *fileDownloadResourceModel, dest string) diag.Diagnostics {
	var diags diag.Diagnostics

	instance := model.Instance.ValueString()
	source := model.Source.ValueString()
	if instance == "" || source == "" {
		diags.AddError("Invalid configuration", "`instance` and `source` must be set")
		return diags
	}

	// Snap's private /tmp is not shared with this provider process.
	home, err := os.UserHomeDir()
	if err != nil {
		diags.AddError("Failed to locate home directory", err.Error())
		return diags
	}
	tempDir, err := os.MkdirTemp(home, "multipass-file-download-direct-*")
	if err != nil {
		diags.AddError("Failed to create temp directory", err.Error())
		return diags
	}
	defer os.RemoveAll(tempDir)

	err = r.client.Transfer(ctx, multipasscli.TransferOptions{
		Sources:     []string{fmt.Sprintf("%s:%s", instance, source)},
		Destination: tempDir,
		Recursive:   model.Recursive.ValueBool(),
		Parents:     true,
	})
	if err != nil {
		diags.AddError("Failed to download from instance", err.Error())
		return diags
	}

	if model.Recursive.ValueBool() {
		sourceDir := filepath.Join(tempDir, filepath.Base(source))
		diags.Append(r.copyDirectory(sourceDir, dest, model)...)
		if diags.HasError() {
			return diags
		}
		hashValue, err := hashDirectory(dest)
		if err != nil {
			diags.AddError("Failed to hash directory", err.Error())
			return diags
		}
		model.ContentHash = types.StringValue(hashValue)
		model.ResolvedDestination = types.StringValue(dest)
		return diags
	}

	targetFile := filepath.Join(tempDir, filepath.Base(source))
	data, err := os.ReadFile(targetFile)
	if err != nil {
		diags.AddError("Failed to read downloaded file", err.Error())
		return diags
	}
	diags.Append(r.writeFileBytes(data, dest, model)...)
	if diags.HasError() {
		return diags
	}
	model.ContentHash = types.StringValue(hashBytes(data))
	return diags
}

func (r *fileDownloadResource) copyDirectory(src, dest string, model *fileDownloadResourceModel) diag.Diagnostics {
	return replaceDownloadDirectory(dest, model, func(stage string) diag.Diagnostics {
		var diags diag.Diagnostics
		if err := copyDirContents(src, stage); err != nil {
			diags.AddError("Failed to copy directory", err.Error())
		}
		return diags
	})
}

// Finish and validate the new tree before moving the previous copy aside.
func replaceDownloadDirectory(dest string, model *fileDownloadResourceModel, write func(string) diag.Diagnostics) diag.Diagnostics {
	var diags diag.Diagnostics
	if err := validateDownloadDirectory(dest); err != nil {
		diags.AddError("Unsafe recursive destination", err.Error())
		return diags
	}
	exists := false
	var mode os.FileMode
	if stat, err := os.Lstat(dest); err == nil {
		exists = true
		mode = stat.Mode()
		if !stat.IsDir() || !model.Overwrite.ValueBool() {
			diags.AddError("Destination exists", fmt.Sprintf("%q must be a directory and overwrite must be true", dest))
			return diags
		}
	} else if !os.IsNotExist(err) {
		diags.AddError("Failed to inspect destination", err.Error())
		return diags
	}
	if err := ensureParentDir(dest, model.CreateParents.ValueBool()); err != nil {
		diags.AddError("Failed to prepare destination", err.Error())
		return diags
	}
	stage, err := os.MkdirTemp(filepath.Dir(dest), ".multipass-download-*")
	if err != nil {
		diags.AddError("Failed to stage download", err.Error())
		return diags
	}
	defer func() {
		_ = os.Chmod(stage, 0o700)
		_ = os.RemoveAll(stage)
	}()
	if !exists {
		// Measure Mkdir's umask-adjusted mode without making staging public.
		probe := filepath.Join(stage, "permissions")
		if err := os.Mkdir(probe, 0o755); err != nil {
			diags.AddError("Failed to prepare directory permissions", err.Error())
			return diags
		}
		info, err := os.Stat(probe)
		if err != nil {
			diags.AddError("Failed to inspect directory permissions", err.Error())
			return diags
		}
		mode = info.Mode()
		if err := os.Remove(probe); err != nil {
			diags.AddError("Failed to prepare directory permissions", err.Error())
			return diags
		}
	}
	diags.Append(write(stage)...)
	if diags.HasError() {
		return diags
	}
	if err := validateDownloadDirectory(stage); err != nil {
		diags.AddError("Unsafe recursive download", err.Error())
		return diags
	}
	if _, err := hashDirectory(stage); err != nil {
		diags.AddError("Failed to validate staged download", err.Error())
		return diags
	}
	if err := os.Chmod(stage, mode); err != nil {
		diags.AddError("Failed to set destination permissions", err.Error())
		return diags
	}
	backup := ""
	if exists {
		backup, err = os.MkdirTemp(filepath.Dir(dest), ".multipass-backup-*")
		if err == nil {
			err = os.Remove(backup)
		}
		if err == nil {
			err = os.Rename(dest, backup)
		}
		if err != nil {
			diags.AddError("Failed to preserve previous download", err.Error())
			return diags
		}
	}
	if err := os.Rename(stage, dest); err != nil {
		diags.AddError("Failed to install download", err.Error())
		if backup != "" {
			if restoreErr := os.Rename(backup, dest); restoreErr != nil {
				diags.AddError("Failed to restore previous download", fmt.Sprintf("Previous copy remains at %q: %v", backup, restoreErr))
			}
		}
		return diags
	}
	if backup != "" {
		if err := os.RemoveAll(backup); err != nil {
			diags.AddWarning("Previous download retained", fmt.Sprintf("New download installed, but old copy remains at %q: %v", backup, err))
		}
	}
	return diags
}
func (r *fileDownloadResource) downloadWithTar(ctx context.Context, model *fileDownloadResourceModel, dest string) diag.Diagnostics {
	var diags diag.Diagnostics

	if model.Recursive.ValueBool() {
		archiveData, d := r.fetchDirectoryTar(ctx, model)
		diags.Append(d...)
		if diags.HasError() {
			return diags
		}
		diags.Append(r.writeDirectoryFromTar(archiveData, dest, model)...)
		if diags.HasError() {
			return diags
		}
		hashValue, err := hashDirectory(dest)
		if err != nil {
			diags.AddError("Failed to hash directory", err.Error())
			return diags
		}
		model.ContentHash = types.StringValue(hashValue)
		model.ResolvedDestination = types.StringValue(dest)
		return diags
	}

	fileData, d := r.fetchFileBytes(ctx, model)
	diags.Append(d...)
	if diags.HasError() {
		return diags
	}

	diags.Append(r.writeFileBytes(fileData, dest, model)...)
	if diags.HasError() {
		return diags
	}

	model.ContentHash = types.StringValue(hashBytes(fileData))
	return diags
}

func (r *fileDownloadResource) fetchFileBytes(ctx context.Context, model *fileDownloadResourceModel) ([]byte, diag.Diagnostics) {
	var diags diag.Diagnostics

	instance := model.Instance.ValueString()
	source := model.Source.ValueString()
	if instance == "" || source == "" {
		diags.AddError("Invalid configuration", "`instance` and `source` must be set")
		return nil, diags
	}

	data, err := r.client.TransferCapture(ctx, multipasscli.TransferOptions{
		Sources:     []string{fmt.Sprintf("%s:%s", instance, source)},
		Destination: "-",
	})
	if err != nil {
		diags.AddError("Failed to download from instance", err.Error())
		return nil, diags
	}
	return data, diags
}

func (r *fileDownloadResource) fetchDirectoryTar(ctx context.Context, model *fileDownloadResourceModel) (data []byte, diags diag.Diagnostics) {
	instance := model.Instance.ValueString()
	source := model.Source.ValueString()
	if instance == "" || source == "" {
		diags.AddError("Invalid configuration", "`instance` and `source` must be set")
		return nil, diags
	}

	tmpTar := fmt.Sprintf("/tmp/multipass-download-%d.tar", time.Now().UnixNano())
	// Archive contents, matching the direct-transfer path's directory layout.
	// Keeping source relative also preserves Multipass's guest working directory.
	createCmd := []string{"tar", "-C", source, "-cf", tmpTar, "."}
	archiveErr := r.client.Exec(ctx, instance, createCmd)

	// Even a failed tar can leave a partial archive. Give cleanup its own
	// deadline in case the original operation timed out or was canceled.
	defer func() {
		if errors.Is(archiveErr, multipasscli.ErrNotStarted) {
			// A cleanup exec could start a stopped VM for a nonexistent archive.
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := r.client.Exec(cleanupCtx, instance, []string{"rm", "-f", tmpTar}); err != nil {
			diags.AddWarning("Failed to remove guest download archive",
				fmt.Sprintf("Check %q on instance %q and remove any remaining archive. Cleanup failed with %v", tmpTar, instance, err))
		}
	}()

	if archiveErr != nil {
		diags.AddError("Failed to archive remote directory", archiveErr.Error())
		return nil, diags
	}

	data, err := r.client.TransferCapture(ctx, multipasscli.TransferOptions{
		Sources:     []string{fmt.Sprintf("%s:%s", instance, tmpTar)},
		Destination: "-",
	})
	if err != nil {
		diags.AddError("Failed to download archive", err.Error())
		return nil, diags
	}
	return data, diags
}

func (r *fileDownloadResource) writeFileBytes(data []byte, dest string, model *fileDownloadResourceModel) diag.Diagnostics {
	var diags diag.Diagnostics

	destPath := dest
	if info, err := os.Stat(dest); err == nil && info.IsDir() {
		destPath = filepath.Join(dest, path.Base(model.Source.ValueString()))
	}

	if _, err := os.Stat(destPath); err == nil && !model.Overwrite.ValueBool() {
		diags.AddError("Destination exists", fmt.Sprintf("File %q already exists and overwrite=false", destPath))
		return diags
	}

	if err := ensureParentDir(destPath, model.CreateParents.ValueBool()); err != nil {
		diags.AddError("Failed to prepare destination", err.Error())
		return diags
	}

	if err := writeDownloadFile(destPath, bytes.NewReader(data)); err != nil {
		diags.AddError("Failed to write destination file", err.Error())
		return diags
	}
	model.ResolvedDestination = types.StringValue(destPath)

	return diags
}

func (r *fileDownloadResource) writeDirectoryFromTar(data []byte, dest string, model *fileDownloadResourceModel) diag.Diagnostics {
	return replaceDownloadDirectory(dest, model, func(stage string) diag.Diagnostics { return extractDownloadTar(data, stage) })
}

func extractDownloadTar(data []byte, dest string) diag.Diagnostics {
	var diags diag.Diagnostics
	tr := tar.NewReader(bytes.NewReader(data))

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			diags.AddError("Failed to read archive", err.Error())
			return diags
		}

		targetPath, err := sanitizeExtractPath(dest, hdr.Name)
		if err != nil {
			diags.AddError("Invalid archive entry", err.Error())
			return diags
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(targetPath, 0o755); err != nil {
				diags.AddError("Failed to create directory", err.Error())
				return diags
			}
		case tar.TypeReg:
			if err := ensureParentDir(targetPath, true); err != nil {
				diags.AddError("Failed to create parent directory", err.Error())
				return diags
			}
			if err := writeDownloadFile(targetPath, tr); err != nil {
				diags.AddError("Failed to extract file", err.Error())
				return diags
			}

		default:
			diags.AddError("Unsupported archive entry", fmt.Sprintf("Entry %q has unsupported type %d", hdr.Name, hdr.Typeflag))
			return diags
		}
	}

	return diags
}

func sanitizeExtractPath(dest, name string) (string, error) {
	localName := filepath.FromSlash(name)
	if !filepath.IsLocal(localName) {
		return "", fmt.Errorf("archive entry %q escapes destination", name)
	}
	return filepath.Join(dest, localName), nil
}

func ensureParentDir(path string, create bool) error {
	parent := filepath.Dir(path)
	if create {
		return os.MkdirAll(parent, 0o755)
	}
	if _, err := os.Stat(parent); err != nil {
		return fmt.Errorf("parent directory %q does not exist (set create_parents=true to create it)", parent)
	}
	return nil
}

func copyDirContents(src, dest string) error {
	return filepath.WalkDir(src, func(current string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(src, current)
		if err != nil {
			return err
		}

		target := filepath.Join(dest, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}

		if err := ensureParentDir(target, true); err != nil {
			return err
		}
		return copyFileContents(current, target)
	})
}

func copyFileContents(src, dest string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	return writeDownloadFile(dest, in)
}

func writeDownloadFile(dest string, source io.Reader) error {
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	// Restrict existing files before writing any newly downloaded secrets.
	if err := out.Chmod(0o600); err != nil {
		return err
	}
	if err := out.Truncate(0); err != nil {
		return err
	}
	if _, err := io.Copy(out, source); err != nil {
		return err
	}
	return out.Close()
}

// Directory ownership must never include the host's home or Terraform project.
func validateDownloadDirectory(dest string) error {
	absolute, err := filepath.Abs(dest)
	if err != nil {
		return err
	}
	dest = absolute
	if resolved, err := filepath.EvalSymlinks(dest); err == nil {
		dest = resolved
	} else if !os.IsNotExist(err) {
		return err
	}
	if filepath.Dir(dest) == dest {
		return fmt.Errorf("refusing ownership of filesystem root %q", dest)
	}
	working, err := os.Getwd()
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	for _, protected := range []string{working, home} {
		if resolved, err := filepath.EvalSymlinks(protected); err == nil {
			protected = resolved
		} else if !os.IsNotExist(err) {
			return err
		}
		if rel, err := filepath.Rel(dest, protected); err == nil && filepath.IsLocal(rel) {
			return fmt.Errorf("refusing ownership of %q because it contains the working or home directory", dest)
		}
	}
	return filepath.WalkDir(dest, func(path string, entry fs.DirEntry, walkErr error) error {
		name := strings.ToLower(filepath.Base(path))
		if name == ".git" || name == ".terraform" || name == ".terraform.lock.hcl" || strings.HasSuffix(name, ".tf") || strings.HasSuffix(name, ".tf.json") || strings.HasSuffix(name, ".tfstate") || strings.HasSuffix(name, ".tfstate.backup") {
			return fmt.Errorf("refusing ownership of project directory %q containing %q; use a dedicated download directory", dest, path)
		}
		if path == dest && os.IsNotExist(walkErr) {
			return nil
		}
		if walkErr != nil {
			return walkErr
		}
		if path == dest {
			if !entry.IsDir() {
				return fmt.Errorf("recursive destination %q is not a directory", dest)
			}
			return nil
		}
		return nil
	})
}
