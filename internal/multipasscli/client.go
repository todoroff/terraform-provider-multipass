package multipasscli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/todoroff/terraform-provider-multipass/internal/models"
)

// ansiRegex matches ANSI escape sequences (CSI codes, cursor movement, etc.)
// emitted by the Multipass CLI on Windows.
var ansiRegex = regexp.MustCompile(`(\x1b\[[0-9;]*[A-Za-z]|\r\n|\r)`)

// The CLI loads a host-wide alias dictionary at startup and saves it on exit.
var aliasWriters = make(chan struct{}, 1)

// Client exposes typed helpers for interacting with the Multipass CLI.
type Client interface {
	Version(ctx context.Context) (models.VersionInfo, error)
	ListZones(ctx context.Context) ([]models.Zone, error)
	ListInstances(ctx context.Context, refresh bool) ([]models.Instance, error)
	GetInstance(ctx context.Context, name string) (*models.Instance, error)
	GetInstanceResources(ctx context.Context, name string) (models.InstanceResources, error)
	SetInstanceResource(ctx context.Context, name string, setting ResourceSetting, value uint64) error
	LaunchInstance(ctx context.Context, opts models.LaunchOptions) error
	Exec(ctx context.Context, instance string, command []string) error
	ExecCapture(ctx context.Context, instance string, command []string) ([]byte, error)
	StartInstance(ctx context.Context, name string) error
	StopInstance(ctx context.Context, name string, force bool) error
	SuspendInstance(ctx context.Context, name string) error
	RestartInstance(ctx context.Context, name string) error
	DeleteInstance(ctx context.Context, name string, purge bool) error
	RecoverInstance(ctx context.Context, name string) error
	GetPrimary(ctx context.Context) (string, error)
	SetPrimary(ctx context.Context, name string) error
	ListImages(ctx context.Context, refresh bool) ([]models.Image, error)
	ListNetworks(ctx context.Context, refresh bool) ([]models.Network, error)
	ListAliases(ctx context.Context, refresh bool) ([]models.Alias, error)
	CurrentAliasContext(ctx context.Context) (string, error)
	CreateAlias(ctx context.Context, alias models.Alias) error
	DeleteAlias(ctx context.Context, name string) error
	ListSnapshots(ctx context.Context, instance string) ([]models.Snapshot, error)
	CreateSnapshot(ctx context.Context, instance, name, comment string) (string, error)
	DeleteSnapshot(ctx context.Context, instance, name string, purge bool) error
	MountsEnabled(ctx context.Context) (bool, error)
	Mount(ctx context.Context, instance string, mount models.Mount) error
	Unmount(ctx context.Context, instance string, mount models.Mount) error
	Transfer(ctx context.Context, opts TransferOptions) error
	TransferCapture(ctx context.Context, opts TransferOptions) ([]byte, error)
}

// Config controls the multipass CLI client instantiation.
type Config struct {
	BinaryPath    string
	Timeout       int    // Seconds
	ServerAddress string // Overrides MULTIPASS_SERVER_ADDRESS for this client's subprocesses when non-empty.
}

type client struct {
	binaryPath    string
	timeout       time.Duration
	serverAddress string

	mu sync.Mutex

	instanceCache *cacheEntry[[]models.Instance]
	imageCache    *cacheEntry[[]models.Image]
	networkCache  *cacheEntry[[]models.Network]
	aliasCache    *cacheEntry[[]models.Alias]
}

// TransferOptions controls multipass transfer behavior.
type TransferOptions struct {
	Sources     []string
	Destination string
	Recursive   bool
	Parents     bool
	// Stdin, when non-nil, is piped to `multipass transfer` as the source
	// (using `-`). This avoids writing a temporary file, which can fail on
	// snap-confined multipass installs that cannot read host paths such as
	// /tmp. Sources is ignored when Stdin is set.
	Stdin []byte
}

const (
	defaultTimeout  = 10 * time.Minute
	cacheTTL        = 3 * time.Second
	jsonFormatFlag  = "--format"
	jsonFormatValue = "json"
)

// NewClient validates the supplied configuration and returns an initialized Client.
func NewClient(ctx context.Context, cfg Config) (Client, error) {
	binary := cfg.BinaryPath
	if binary == "" {
		binary = "multipass"
	}

	if !strings.Contains(binary, "/") && !strings.Contains(binary, "\\") {
		// Look up in PATH to produce early errors.
		if _, err := exec.LookPath(binary); err != nil {
			return nil, fmt.Errorf("unable to find multipass binary %q in PATH: %w", binary, err)
		}
	}

	timeout := defaultTimeout
	if cfg.Timeout > 0 {
		timeout = time.Duration(cfg.Timeout) * time.Second
	}

	return &client{
		binaryPath:    binary,
		timeout:       timeout,
		serverAddress: cfg.ServerAddress,
	}, nil
}

func (c *client) Version(ctx context.Context) (models.VersionInfo, error) {
	var payload models.VersionInfo
	if err := c.runJSON(ctx, &payload, "version"); err != nil {
		return payload, err
	}
	return payload, nil
}

func (c *client) ListInstances(ctx context.Context, refresh bool) ([]models.Instance, error) {
	c.mu.Lock()
	if !refresh && c.instanceCache.valid(time.Now()) {
		defer c.mu.Unlock()
		return cloneInstances(c.instanceCache.value), nil
	}
	c.mu.Unlock()

	var payload listResponse
	if err := c.runJSON(ctx, &payload, "list"); err != nil {
		return nil, err
	}

	instances := payload.toModel()

	c.mu.Lock()
	c.instanceCache = newCacheEntry(instances, cacheTTL)
	c.mu.Unlock()

	return cloneInstances(instances), nil
}

func (c *client) GetInstance(ctx context.Context, name string) (*models.Instance, error) {
	var payload infoResponse
	if err := c.runJSON(ctx, &payload, "info", name); err != nil {
		if errorsIsNotFound(err) {
			return nil, ErrNotFound
		}
		return nil, err
	}

	inst, err := payload.toModel(name)
	if err != nil {
		return nil, err
	}

	return inst, nil
}

func (c *client) LaunchInstance(ctx context.Context, opts models.LaunchOptions) error {
	for _, mount := range opts.Mounts {
		if mount.ReadOnly {
			return fmt.Errorf("%w: read-only mounts are not supported by the Multipass CLI", ErrNotStarted)
		}
	}
	if opts.CloudInitInline != "" && opts.CloudInitFile != "" {
		return fmt.Errorf("%w: only one of CloudInitInline or CloudInitFile may be set", ErrNotStarted)
	}

	args := []string{"launch"}
	if opts.Zone != "" {
		args = append(args, "--zone", opts.Zone)
	}
	if opts.Name != "" {
		args = append(args, "--name", opts.Name)
	}
	if opts.Image != "" {
		args = append(args, opts.Image)
	}
	if opts.CPUs > 0 {
		args = append(args, "--cpus", fmt.Sprintf("%d", opts.CPUs))
	}
	if opts.Memory != "" {
		args = append(args, "--memory", opts.Memory)
	}
	if opts.Disk != "" {
		args = append(args, "--disk", opts.Disk)
	}
	// Inline cloud-init is piped via stdin (`--cloud-init -`) so we don't
	// have to stage a temporary file that snap-confined multipass installs
	// cannot read. File-based cloud-init is passed through as a path; the
	// user is responsible for placing it somewhere multipass can see.
	var stdin []byte
	if opts.CloudInitInline != "" {
		args = append(args, "--cloud-init", "-")
		stdin = []byte(opts.CloudInitInline)
	} else if opts.CloudInitFile != "" {
		args = append(args, "--cloud-init", opts.CloudInitFile)
	}
	for _, net := range opts.Networks {
		if net.Name == "" {
			continue
		}
		value := net.Name
		var extras []string
		if net.Mode != "" {
			extras = append(extras, fmt.Sprintf("mode=%s", net.Mode))
		}
		if net.Mac != "" {
			extras = append(extras, fmt.Sprintf("mac=%s", net.Mac))
		}
		if len(extras) > 0 {
			value = strings.Join(append([]string{"name=" + net.Name}, extras...), ",")
		}
		args = append(args, "--network", value)
	}
	for _, mount := range opts.Mounts {
		if mount.HostPath == "" || mount.InstancePath == "" {
			continue
		}
		spec := fmt.Sprintf("%s:%s", mount.HostPath, mount.InstancePath)
		args = append(args, "--mount", spec)
	}

	// Align the Multipass CLI's own --timeout with the context deadline (which
	// may come from a per-resource timeout) or fall back to the client default.
	cliTimeout := c.timeout
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining > 0 {
			cliTimeout = remaining
		}
	}
	// Multipass rejects zero. The context still enforces sub-second deadlines.
	args = append(args, "--timeout", fmt.Sprintf("%d", max(1, int(cliTimeout.Seconds()))))

	if _, err := c.runWithStdin(ctx, stdin, args...); err != nil {
		var cliErr *CLIError
		if errors.As(err, &cliErr) {
			diagnostic := cliErr.Diagnostic()
			detail, ok := strings.CutPrefix(diagnostic, "launch failed: ")
			detail = strings.TrimPrefix(detail, "The following errors occurred:\n")
			if ok && (detail == fmt.Sprintf("instance %q already exists", opts.Name) || detail == fmt.Sprintf("instance %q is being prepared", opts.Name)) {
				// A definitive collision takes precedence even if the deadline
				// elapsed while collecting the command's exit status.
				return fmt.Errorf("%w: %w", ErrAlreadyExists, cliErr)
			}
			if diagnostic == "Timed out waiting for instance launch." {
				return fmt.Errorf("%w: %w", ErrTimeout, cliErr)
			}
		}
		return err
	}

	c.invalidateInstances()
	return nil
}

func (c *client) Exec(ctx context.Context, instance string, command []string) error {
	_, err := c.ExecCapture(ctx, instance, command)
	return err
}

func (c *client) ExecCapture(ctx context.Context, instance string, command []string) ([]byte, error) {
	if instance == "" {
		return nil, fmt.Errorf("instance name is required for exec")
	}
	if len(command) == 0 {
		return nil, fmt.Errorf("exec command cannot be empty")
	}

	// Match transfer's guest-relative paths even when the host working
	// directory is mounted in the instance.
	args := []string{"exec", "--no-map-working-directory", instance, "--"}
	args = append(args, command...)

	return c.run(ctx, args...)
}

func (c *client) StartInstance(ctx context.Context, name string) error {
	return c.runSimple(ctx, "start", name)
}

func (c *client) StopInstance(ctx context.Context, name string, force bool) error {
	args := []string{"stop"}
	if force {
		args = append(args, "--cancel")
	}
	args = append(args, name)
	if _, err := c.run(ctx, args...); err != nil {
		return err
	}
	return nil
}

func (c *client) SuspendInstance(ctx context.Context, name string) error {
	return c.runSimple(ctx, "suspend", name)
}

func (c *client) RestartInstance(ctx context.Context, name string) error {
	return c.runSimple(ctx, "restart", name)
}

func (c *client) DeleteInstance(ctx context.Context, name string, purge bool) error {
	args := []string{"delete"}
	if purge {
		args = append(args, "--purge")
	}
	args = append(args, name)
	if err := c.runSimple(ctx, args...); err != nil {
		return err
	}
	c.invalidateInstances()
	return nil
}

func (c *client) RecoverInstance(ctx context.Context, name string) error {
	return c.runSimple(ctx, "recover", name)
}

func (c *client) GetPrimary(ctx context.Context) (string, error) {
	out, err := c.run(ctx, "get", "--raw", "client.primary-name")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(ansiRegex.ReplaceAllString(string(out), "")), nil
}

func (c *client) SetPrimary(ctx context.Context, name string) error {
	if name == "" {
		return fmt.Errorf("name is required to set primary")
	}
	arg := fmt.Sprintf("client.primary-name=%s", name)
	return c.runSimple(ctx, "set", arg)
}

func (c *client) ListImages(ctx context.Context, refresh bool) ([]models.Image, error) {
	c.mu.Lock()
	if !refresh && c.imageCache.valid(time.Now()) {
		defer c.mu.Unlock()
		return cloneImages(c.imageCache.value), nil
	}
	c.mu.Unlock()

	var payload findResponse
	if err := c.runJSON(ctx, &payload, "find"); err != nil {
		return nil, err
	}

	images := payload.toModel()

	c.mu.Lock()
	c.imageCache = newCacheEntry(images, cacheTTL)
	c.mu.Unlock()

	return cloneImages(images), nil
}

func (c *client) ListNetworks(ctx context.Context, refresh bool) ([]models.Network, error) {
	c.mu.Lock()
	if !refresh && c.networkCache.valid(time.Now()) {
		defer c.mu.Unlock()
		return cloneNetworks(c.networkCache.value), nil
	}
	c.mu.Unlock()

	var payload networksResponse
	if err := c.runJSON(ctx, &payload, "networks"); err != nil {
		return nil, err
	}

	networks := payload.toModel()

	c.mu.Lock()
	c.networkCache = newCacheEntry(networks, cacheTTL)
	c.mu.Unlock()

	return cloneNetworks(networks), nil
}

func (c *client) ListAliases(ctx context.Context, refresh bool) ([]models.Alias, error) {
	c.mu.Lock()
	if !refresh && c.aliasCache.valid(time.Now()) {
		defer c.mu.Unlock()
		return cloneAliases(c.aliasCache.value), nil
	}
	c.mu.Unlock()

	var payload aliasesResponse
	if err := c.runJSON(ctx, &payload, "aliases"); err != nil {
		return nil, err
	}

	aliases := payload.toModel()

	c.mu.Lock()
	c.aliasCache = newCacheEntry(aliases, cacheTTL)
	c.mu.Unlock()

	return cloneAliases(aliases), nil
}

func (c *client) CreateAlias(ctx context.Context, alias models.Alias) error {
	if alias.Name == "" || alias.Instance == "" || alias.Command == "" {
		return fmt.Errorf("alias requires name, instance, and command")
	}
	if alias.Context != "" {
		current, err := c.CurrentAliasContext(ctx)
		if err != nil {
			return err
		}
		if current != alias.Context {
			return fmt.Errorf("select alias context %q with multipass prefer before creating or updating this alias (current context: %q)", alias.Context, current)
		}
	}
	args := []string{"alias", "--no-map-working-directory"}

	command := AliasCommand(alias.Command, alias.WorkingDirectory)

	args = append(args, fmt.Sprintf("%s:%s", alias.Instance, command))
	args = append(args, alias.Name)

	if _, err := c.run(ctx, args...); err != nil {
		return err
	}
	c.invalidateAliases()
	return nil
}

func (c *client) CurrentAliasContext(ctx context.Context) (string, error) {
	var payload aliasesResponse
	if err := c.runJSON(ctx, &payload, "aliases"); err != nil {
		return "", err
	}
	if payload.ActiveContext == "" {
		return "", fmt.Errorf("multipass did not report its active alias context")
	}
	return payload.ActiveContext, nil
}

func (c *client) DeleteAlias(ctx context.Context, name string) error {
	if name == "" {
		return fmt.Errorf("alias name is required")
	}
	if _, err := c.run(ctx, "unalias", name); err != nil {
		return err
	}
	c.invalidateAliases()
	return nil
}

func (c *client) ListSnapshots(ctx context.Context, instance string) ([]models.Snapshot, error) {
	var payload snapshotListResponse
	if err := c.runJSON(ctx, &payload, "list", "--snapshots"); err != nil {
		return nil, err
	}
	return payload.toModel(instance), nil
}

func (c *client) CreateSnapshot(ctx context.Context, instance, name, comment string) (string, error) {
	if instance == "" {
		return "", fmt.Errorf("instance name is required for snapshots")
	}
	args := []string{"snapshot"}
	if name != "" {
		args = append(args, "--name", name)
	}
	if comment != "" {
		args = append(args, "--comment", comment)
	}
	args = append(args, instance)

	out, err := c.run(ctx, args...)
	if err != nil {
		return "", err
	}

	// Output format: "Snapshot taken: instance.snapshotName"
	// Strip ANSI escape sequences that Multipass emits on Windows.
	line := strings.TrimSpace(ansiRegex.ReplaceAllString(string(out), ""))
	if line == "" {
		// Fall back to the requested name.
		return name, nil
	}
	parts := strings.Split(line, ":")
	last := strings.TrimSpace(parts[len(parts)-1])
	if last == "" {
		return name, nil
	}
	// last is "instance.snapshot"
	if dot := strings.Index(last, "."); dot != -1 && dot+1 < len(last) {
		return last[dot+1:], nil
	}
	return name, nil
}

func (c *client) DeleteSnapshot(ctx context.Context, instance, name string, purge bool) error {
	if instance == "" || name == "" {
		return fmt.Errorf("instance and snapshot name are required")
	}
	target := fmt.Sprintf("%s.%s", instance, name)
	args := []string{"delete"}
	if purge {
		args = append(args, "--purge")
	}
	args = append(args, target)
	if _, err := c.run(ctx, args...); err != nil {
		return err
	}
	return nil
}

func (c *client) MountsEnabled(ctx context.Context) (bool, error) {
	out, err := c.run(ctx, "get", "--raw", "local.privileged-mounts")
	if err != nil {
		return false, err
	}
	value := strings.TrimSpace(ansiRegex.ReplaceAllString(string(out), ""))
	switch strings.ToLower(value) {
	case "true", "on", "yes", "1":
		return true, nil
	case "false", "off", "no", "0":
		return false, nil
	default:
		return false, fmt.Errorf("invalid local.privileged-mounts setting %q", value)
	}
}

func (c *client) Mount(ctx context.Context, instance string, mount models.Mount) error {
	if mount.ReadOnly {
		return fmt.Errorf("read-only mounts are not supported by the Multipass CLI")
	}
	if instance == "" {
		return fmt.Errorf("instance name is required for mount")
	}
	if mount.HostPath == "" {
		return fmt.Errorf("host path is required for mount")
	}
	if mount.InstancePath == "" {
		return fmt.Errorf("instance path is required for mount")
	}

	target := fmt.Sprintf("%s:%s", instance, mount.InstancePath)

	if _, err := c.run(ctx, "mount", mount.HostPath, target); err != nil {
		return err
	}

	c.invalidateInstances()
	return nil
}

func (c *client) Unmount(ctx context.Context, instance string, mount models.Mount) error {
	if instance == "" {
		return fmt.Errorf("instance name is required for umount")
	}

	if mount.InstancePath == "" {
		return fmt.Errorf("instance path is required for umount")
	}
	// Multiple separators can leave the CLI without a target and cause it
	// to remove every mount on the instance.
	if strings.Contains(instance, ":") || strings.Contains(mount.InstancePath, ":") {
		return fmt.Errorf("cannot safely unmount a target containing a colon")
	}

	if _, err := c.run(ctx, "umount", instance+":"+mount.InstancePath); err != nil {
		return err
	}

	c.invalidateInstances()
	return nil
}

func (c *client) Transfer(ctx context.Context, opts TransferOptions) error {
	if opts.Stdin == nil && len(opts.Sources) == 0 {
		return fmt.Errorf("at least one source is required for transfer")
	}
	if opts.Destination == "" {
		return fmt.Errorf("destination path is required for transfer")
	}

	args := buildTransferArgs(opts)

	if _, err := c.runWithStdin(ctx, opts.Stdin, args...); err != nil {
		return err
	}
	return nil
}

func (c *client) TransferCapture(ctx context.Context, opts TransferOptions) ([]byte, error) {
	if opts.Stdin != nil {
		// Capture reads bytes from multipass into memory (destination="-").
		// Combining that with stdin input (source="-") would be nonsensical
		// and would cause multipass to block waiting for data.
		return nil, fmt.Errorf("stdin input is not supported for capture transfers")
	}
	if len(opts.Sources) == 0 {
		return nil, fmt.Errorf("at least one source is required for transfer")
	}
	if opts.Destination == "" {
		return nil, fmt.Errorf("destination path is required for transfer")
	}

	args := buildTransferArgs(opts)
	return c.run(ctx, args...)
}

func buildTransferArgs(opts TransferOptions) []string {
	args := []string{"transfer"}
	if opts.Recursive {
		args = append(args, "--recursive")
	}
	if opts.Parents {
		args = append(args, "--parents")
	}
	if opts.Stdin != nil {
		args = append(args, "-")
	} else {
		args = append(args, opts.Sources...)
	}
	args = append(args, opts.Destination)
	return args
}

func (c *client) runSimple(ctx context.Context, args ...string) error {
	_, err := c.run(ctx, args...)
	return err
}

func (c *client) runJSON(ctx context.Context, dest any, args ...string) error {
	args = append(args, jsonFormatFlag, jsonFormatValue)
	out, err := c.run(ctx, args...)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(out, dest); err != nil {
		return fmt.Errorf("unable to parse multipass JSON output for %q: %w", strings.Join(args, " "), err)
	}
	return nil
}

func (c *client) run(ctx context.Context, args ...string) ([]byte, error) {
	return c.runWithStdin(ctx, nil, args...)
}

func (c *client) runWithStdin(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	// Respect per-operation deadlines set by the caller (e.g. per-resource
	// timeouts). Only apply the client-level default when the context does
	// not already carry a deadline.
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}

	if len(args) > 0 {
		switch args[0] {
		case "alias", "unalias", "delete", "purge", "prefer", "launch":
			select {
			case aliasWriters <- struct{}{}:
				defer func() { <-aliasWriters }()
			case <-ctx.Done():
				return nil, fmt.Errorf("%w: waiting for alias dictionary: %w", ErrNotStarted, ctx.Err())
			}
		}
	}

	cmd := exec.CommandContext(ctx, c.binaryPath, args...)
	if c.serverAddress != "" {
		// Set only the child environment so provider aliases can target different
		// daemons concurrently. os/exec uses the last value for duplicate keys
		// (case-insensitively on Windows), preserving the rest of the environment.
		cmd.Env = append(cmd.Environ(), "MULTIPASS_SERVER_ADDRESS="+c.serverAddress)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNotStarted, err)
	}
	err := cmd.Wait()
	if err == nil {
		return stdout.Bytes(), nil
	}

	stdoutStr := strings.TrimSpace(ansiRegex.ReplaceAllString(stdout.String(), ""))
	stderrStr := strings.TrimSpace(ansiRegex.ReplaceAllString(strings.ReplaceAll(stderr.String(), "\r\n", "\n"), ""))

	cliErr := &CLIError{
		Command: strings.Join(args, " "),
		Stdout:  stdoutStr,
		Stderr:  stderrStr,
		Err:     err,
	}
	if ctx.Err() == context.DeadlineExceeded {
		return nil, fmt.Errorf("%w: %w", ErrTimeout, cliErr)
	}
	if isNotFoundError(args, stderrStr) {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, stderrStr)
	}
	return nil, cliErr
}

func (c *client) invalidateInstances() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.instanceCache = nil
}

func (c *client) invalidateAliases() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.aliasCache = nil
}

func cloneInstances(in []models.Instance) []models.Instance {
	out := make([]models.Instance, len(in))
	copy(out, in)
	return out
}

func cloneImages(in []models.Image) []models.Image {
	out := make([]models.Image, len(in))
	copy(out, in)
	return out
}

func cloneNetworks(in []models.Network) []models.Network {
	out := make([]models.Network, len(in))
	copy(out, in)
	return out
}

func cloneAliases(in []models.Alias) []models.Alias {
	out := make([]models.Alias, len(in))
	copy(out, in)
	return out
}

// AliasCommand returns the command string for a multipass alias. When dir is
// non-empty the command is wrapped so it executes in that directory.
func AliasCommand(command, dir string) string {
	if dir != "" {
		return "bash -c " + shellQuote("cd -- "+shellQuote(dir)+" && exec "+command)
	}
	return command
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func errorsIsNotFound(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, ErrNotFound)
}
