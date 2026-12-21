package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"
)

const noneValue = "<none>"

// cliRuntime drives a Docker-compatible CLI (docker or podman).
type cliRuntime struct {
	kind   RuntimeKind
	bin    string
	runner CommandRunner
	now    func() time.Time
}

func newCLIRuntime(kind RuntimeKind, runner CommandRunner) *cliRuntime {
	return &cliRuntime{kind: kind, bin: string(kind), runner: runner, now: time.Now}
}

// Kind returns the runtime kind.
func (r *cliRuntime) Kind() RuntimeKind { return r.kind }

// run executes `<bin> args...` and wraps failures with the command line.
func (r *cliRuntime) run(ctx context.Context, args ...string) ([]byte, error) {
	out, err := r.runner.Run(ctx, r.bin, args...)
	if err != nil {
		return out, fmt.Errorf("%s %s: %w", r.bin, strings.Join(args, " "), err)
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// JSON decoding helpers
// ---------------------------------------------------------------------------

// decodeRecords decodes either a JSON array (Podman) or a stream of
// newline-delimited JSON objects (Docker).
func decodeRecords[T any](out []byte) ([]T, error) {
	trimmed := bytes.TrimSpace(out)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if trimmed[0] == '[' {
		var records []T
		if err := json.Unmarshal(trimmed, &records); err != nil {
			return nil, err
		}
		return records, nil
	}
	var records []T
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	for {
		var rec T
		if err := dec.Decode(&rec); err != nil {
			if errors.Is(err, io.EOF) {
				return records, nil
			}
			return nil, err
		}
		records = append(records, rec)
	}
}

// stringList decodes a JSON string, array of strings or null.
type stringList []string

func (s *stringList) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if bytes.Equal(b, []byte("null")) {
		*s = nil
		return nil
	}
	if len(b) > 0 && b[0] == '"' {
		var one string
		if err := json.Unmarshal(b, &one); err != nil {
			return err
		}
		*s = stringList{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return err
	}
	*s = many
	return nil
}

// flexString decodes a JSON string, or a number of Unix seconds.
type flexString string

func (f *flexString) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if bytes.Equal(b, []byte("null")) {
		*f = ""
		return nil
	}
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*f = flexString(s)
		return nil
	}
	var n int64
	if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	*f = flexString(time.Unix(n, 0).UTC().Format(time.RFC3339))
	return nil
}

// sizeString decodes a JSON string or integer byte count as raw text.
type sizeString string

func (s *sizeString) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if bytes.Equal(b, []byte("null")) {
		*s = ""
		return nil
	}
	if len(b) > 0 && b[0] == '"' {
		var str string
		if err := json.Unmarshal(b, &str); err != nil {
			return err
		}
		*s = sizeString(str)
		return nil
	}
	var n int64
	if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	*s = sizeString(strconv.FormatInt(n, 10))
	return nil
}

// formatImageSize formats a raw Docker size string (passed through trimmed)
// or Podman integer byte count (formatted in decimal SI units).
func formatImageSize(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return raw
	}
	const (
		kb = 1000
		mb = 1000 * kb
		gb = 1000 * mb
		tb = 1000 * gb
	)
	switch {
	case n >= tb:
		return fmt.Sprintf("%.1fTB", float64(n)/tb)
	case n >= gb:
		return fmt.Sprintf("%.1fGB", float64(n)/gb)
	case n >= mb:
		return fmt.Sprintf("%.0fMB", float64(n)/mb)
	case n >= kb:
		return fmt.Sprintf("%.0fkB", float64(n)/kb)
	default:
		return fmt.Sprintf("%dB", n)
	}
}

// ---------------------------------------------------------------------------
// Reference helpers
// ---------------------------------------------------------------------------

// normalizeRef strips the implicit Docker Hub registry prefixes and adds the
// implicit :latest tag so that references from Docker and Podman compare equal.
func normalizeRef(ref string) string {
	ref = stripDefaultRegistry(strings.TrimSpace(ref))
	if ref == "" || strings.HasPrefix(ref, "sha256:") {
		return ref
	}
	if strings.Contains(ref, "@") {
		return ref
	}
	if _, tag := splitRef(ref); tag == "" {
		ref += ":latest"
	}
	return ref
}

// stripDefaultRegistry removes the implicit Docker Hub registry prefix.
func stripDefaultRegistry(ref string) string {
	for _, prefix := range []string{"docker.io/library/", "index.docker.io/library/", "docker.io/", "index.docker.io/"} {
		if strings.HasPrefix(ref, prefix) {
			return strings.TrimPrefix(ref, prefix)
		}
	}
	return ref
}

// splitRef splits repository:tag; tag is empty when there is none.
func splitRef(ref string) (repo, tag string) {
	slash := strings.LastIndex(ref, "/")
	colon := strings.LastIndex(ref, ":")
	if colon > slash {
		return ref[:colon], ref[colon+1:]
	}
	return ref, ""
}

func normalizeID(id string) string { return strings.TrimPrefix(strings.TrimSpace(id), "sha256:") }

// ---------------------------------------------------------------------------
// Images
// ---------------------------------------------------------------------------

// imageRecord covers the fields of Docker (one row per tag) and Podman
// (one entry per image with RepoTags) image listings. encoding/json matches
// field names case-insensitively, so Podman's "Id" binds to ID.
type imageRecord struct {
	ID          string
	Repository  string
	Tag         string
	Digest      string
	CreatedAt   string
	Created     flexString
	Size        sizeString
	VirtualSize sizeString
	RepoTags    stringList
	RepoDigests stringList
}

// ListImages lists tagged local images, one entry per tag.
func (r *cliRuntime) ListImages(ctx context.Context) ([]LocalImage, error) {
	out, err := r.run(ctx, "images", "--digests", "--no-trunc", "--format", "json")
	if err != nil {
		return nil, err
	}
	records, err := decodeRecords[imageRecord](out)
	if err != nil {
		return nil, fmt.Errorf("parse %s images output: %w", r.bin, err)
	}

	var images []LocalImage
	for _, rec := range records {
		created := rec.CreatedAt
		if created == "" {
			created = string(rec.Created)
		}
		rawSize := string(rec.Size)
		if rawSize == "" {
			rawSize = string(rec.VirtualSize)
		}
		size := formatImageSize(rawSize)

		var digests []string
		for _, d := range rec.RepoDigests {
			if d != "" && !strings.Contains(d, noneValue) {
				digests = append(digests, stripDefaultRegistry(d))
			}
		}

		refs := append([]string(nil), rec.RepoTags...)
		if rec.Repository != "" {
			refs = append(refs, rec.Repository+":"+rec.Tag)
			if len(digests) == 0 && rec.Digest != "" && rec.Digest != noneValue && rec.Repository != noneValue {
				digests = append(digests, stripDefaultRegistry(rec.Repository)+"@"+rec.Digest)
			}
		}

		for _, ref := range refs {
			if strings.Contains(ref, noneValue) {
				continue
			}
			ref = normalizeRef(ref)
			repo, tag := splitRef(ref)
			images = append(images, LocalImage{
				ID:          rec.ID,
				Reference:   ref,
				Repository:  repo,
				Tag:         tag,
				RepoDigests: digests,
				Created:     created,
				Size:        size,
			})
		}
	}
	return images, nil
}

// ---------------------------------------------------------------------------
// Containers
// ---------------------------------------------------------------------------

type containerRecord struct {
	ID      string
	Names   stringList
	Image   string
	ImageID string
	State   string
}

// ListContainers lists all containers, running or not.
func (r *cliRuntime) ListContainers(ctx context.Context) ([]ContainerInfo, error) {
	out, err := r.run(ctx, "ps", "-a", "--no-trunc", "--format", "json")
	if err != nil {
		return nil, err
	}
	records, err := decodeRecords[containerRecord](out)
	if err != nil {
		return nil, fmt.Errorf("parse %s ps output: %w", r.bin, err)
	}

	containers := make([]ContainerInfo, 0, len(records))
	for _, rec := range records {
		var name string
		if len(rec.Names) > 0 {
			name = strings.TrimPrefix(strings.Split(rec.Names[0], ",")[0], "/")
		}
		imageID := rec.ImageID
		if imageID == "" && strings.HasPrefix(rec.Image, "sha256:") {
			// Docker reports the image ID in place of the name once the tag
			// has moved to a newer image.
			imageID = rec.Image
		}
		containers = append(containers, ContainerInfo{
			ID:      rec.ID,
			Name:    name,
			Image:   rec.Image,
			ImageID: imageID,
			State:   rec.State,
			Running: strings.EqualFold(rec.State, "running"),
		})
	}
	return containers, nil
}

// ContainersForImage returns containers created from img, matched by image ID
// or image reference.
func (r *cliRuntime) ContainersForImage(ctx context.Context, img LocalImage) ([]ContainerInfo, error) {
	all, err := r.ListContainers(ctx)
	if err != nil {
		return nil, err
	}
	var matched []ContainerInfo
	for _, c := range all {
		byID := c.ImageID != "" && img.ID != "" && normalizeID(c.ImageID) == normalizeID(img.ID)
		byRef := c.Image != "" && normalizeRef(c.Image) == normalizeRef(img.Reference)
		if byID || byRef {
			matched = append(matched, c)
		}
	}
	return matched, nil
}

// PullImage pulls ref from its registry.
func (r *cliRuntime) PullImage(ctx context.Context, ref string) error {
	_, err := r.run(ctx, "pull", ref)
	return err
}

// ---------------------------------------------------------------------------
// Recreate
// ---------------------------------------------------------------------------

type inspectPortBinding struct {
	HostIP   string `json:"HostIp"`
	HostPort string
}

type inspectMount struct {
	Type     string
	Source   string
	Target   string
	ReadOnly bool
}

type inspectDevice struct {
	PathOnHost        string
	PathInContainer   string
	CgroupPermissions string
}

type inspectNetwork struct {
	Aliases []string
}

type inspectResult struct {
	ID     string
	Name   string
	Config struct {
		Env          []string
		Cmd          stringList
		Entrypoint   stringList
		WorkingDir   string
		User         string
		Labels       map[string]string
		ExposedPorts map[string]json.RawMessage
		Hostname     string
	}
	HostConfig struct {
		Binds         []string
		Mounts        []inspectMount
		PortBindings  map[string][]inspectPortBinding
		RestartPolicy struct {
			Name              string
			MaximumRetryCount int
		}
		NetworkMode string
		Privileged  bool
		CapAdd      []string
		CapDrop     []string
		ExtraHosts  []string
		Devices     []inspectDevice
	}
	NetworkSettings struct {
		Networks map[string]inspectNetwork
	}
}

// extraNetwork is a secondary network to attach after create.
type extraNetwork struct {
	name    string
	aliases []string
}

// createPlan is the full set of commands needed to rebuild a container.
type createPlan struct {
	createArgs []string
	connects   [][]string
}

// RecreateContainer replaces container c with a new one using newImageRef,
// preserving its configuration. The old container is kept as a backup until
// the new one has been created (and started, when c was running); any failure
// rolls the backup back into place.
func (r *cliRuntime) RecreateContainer(ctx context.Context, c ContainerInfo, newImageRef string) error {
	out, err := r.run(ctx, "inspect", c.ID)
	if err != nil {
		return err
	}
	var inspected []inspectResult
	if err := json.Unmarshal(bytes.TrimSpace(out), &inspected); err != nil {
		return fmt.Errorf("parse %s inspect output for %s: %w", r.bin, c.ID, err)
	}
	if len(inspected) == 0 {
		return fmt.Errorf("%s inspect %s returned no results", r.bin, c.ID)
	}
	info := inspected[0]

	name := c.Name
	if name == "" {
		name = strings.TrimPrefix(info.Name, "/")
	}
	if name == "" {
		return fmt.Errorf("container %s has no name", c.ID)
	}
	backup := fmt.Sprintf("%s-buoy-backup-%d", name, r.now().Unix())
	plan := buildCreatePlan(info, name, newImageRef)

	if c.Running {
		if _, err := r.run(ctx, "stop", c.ID); err != nil {
			return err
		}
	}
	if _, err := r.run(ctx, "rename", c.ID, backup); err != nil {
		if c.Running {
			if _, startErr := r.run(ctx, "start", c.ID); startErr != nil {
				err = errors.Join(err, fmt.Errorf("restart original: %w", startErr))
			}
		}
		return err
	}

	if err := r.createAndStart(ctx, c, name, plan); err != nil {
		return errors.Join(err, r.rollback(ctx, c, name, backup))
	}

	if _, err := r.run(ctx, "rm", backup); err != nil {
		return fmt.Errorf("container %s recreated but backup %s was not removed: %w", name, backup, err)
	}
	return nil
}

func (r *cliRuntime) createAndStart(ctx context.Context, c ContainerInfo, name string, plan createPlan) error {
	if _, err := r.run(ctx, plan.createArgs...); err != nil {
		return err
	}
	for _, args := range plan.connects {
		if _, err := r.run(ctx, args...); err != nil {
			return err
		}
	}
	if c.Running {
		if _, err := r.run(ctx, "start", name); err != nil {
			return err
		}
	}
	return nil
}

// rollback removes any partial new container, restores the backup's name and
// restarts it when it was running. Failures are collected, not short-circuited.
func (r *cliRuntime) rollback(ctx context.Context, c ContainerInfo, name, backup string) error {
	var errs []error
	// Rollback must still run if ctx was cancelled mid-operation.
	ctx = context.WithoutCancel(ctx)
	// There is no partial container when create itself failed, so a failure
	// here is only reported if the rename below fails as well.
	_, rmErr := r.run(ctx, "rm", "-f", name)
	if _, err := r.run(ctx, "rename", backup, name); err != nil {
		errs = append(errs, fmt.Errorf("rollback rename: %w", err))
		if rmErr != nil {
			errs = append(errs, fmt.Errorf("rollback remove partial container: %w", rmErr))
		}
		return errors.Join(errs...)
	}
	if c.Running {
		if _, err := r.run(ctx, "start", name); err != nil {
			errs = append(errs, fmt.Errorf("rollback restart: %w", err))
		}
	}
	return errors.Join(errs...)
}

// buildCreatePlan translates inspect output into a `create` command and the
// `network connect` commands for secondary networks.
func buildCreatePlan(info inspectResult, name, imageRef string) createPlan {
	cfg := info.Config
	host := info.HostConfig

	mode := host.NetworkMode
	sharedNetwork := mode == "host" || mode == "none" || strings.HasPrefix(mode, "container:")

	args := []string{"create", "--name", name}
	add := func(a ...string) { args = append(args, a...) }

	for _, e := range cfg.Env {
		add("-e", e)
	}
	if cfg.WorkingDir != "" {
		add("--workdir", cfg.WorkingDir)
	}
	if cfg.User != "" {
		add("--user", cfg.User)
	}
	for _, k := range sortedKeys(cfg.Labels) {
		add("--label", k+"="+cfg.Labels[k])
	}
	// Skip the auto-generated hostname (the old short container ID) and
	// hostnames that conflict with a shared network namespace.
	if cfg.Hostname != "" && !sharedNetwork && !isShortIDOf(cfg.Hostname, info.ID) {
		add("--hostname", cfg.Hostname)
	}

	if !sharedNetwork {
		for _, port := range sortedKeys(cfg.ExposedPorts) {
			add("--expose", port)
		}
		for _, port := range sortedKeys(host.PortBindings) {
			for _, b := range host.PortBindings[port] {
				add("-p", publishSpec(b, port))
			}
		}
	}

	for _, b := range host.Binds {
		add("-v", b)
	}
	for _, m := range host.Mounts {
		add("--mount", mountSpec(m))
	}

	if p := restartPolicy(host.RestartPolicy.Name, host.RestartPolicy.MaximumRetryCount); p != "" {
		add("--restart", p)
	}
	if host.Privileged {
		add("--privileged")
	}
	for _, capability := range host.CapAdd {
		add("--cap-add", capability)
	}
	for _, capability := range host.CapDrop {
		add("--cap-drop", capability)
	}
	for _, h := range host.ExtraHosts {
		add("--add-host", h)
	}
	for _, d := range host.Devices {
		add("--device", deviceSpec(d))
	}

	var connects [][]string
	primary := mode
	if primary != "" && primary != "default" {
		add("--network", primary)
	}
	if !sharedNetwork {
		primaryNet := primary
		if primaryNet == "" || primaryNet == "default" {
			primaryNet = "bridge"
		}
		builtinDefault := primaryNet == "bridge"
		shortID := shortID(info.ID)
		for _, alias := range filterOut(info.NetworkSettings.Networks[primaryNet].Aliases, shortID) {
			add("--network-alias", alias)
		}
		for _, netName := range sortedKeys(info.NetworkSettings.Networks) {
			if netName == primaryNet || (builtinDefault && (netName == "bridge" || netName == "podman")) {
				continue
			}
			connect := []string{"network", "connect"}
			for _, alias := range filterOut(info.NetworkSettings.Networks[netName].Aliases, shortID) {
				connect = append(connect, "--alias", alias)
			}
			connects = append(connects, append(connect, netName, name))
		}
	}

	// Entrypoint takes a single value on the CLI; any further elements are
	// passed as leading arguments to it.
	var trailing []string
	if len(cfg.Entrypoint) > 0 {
		add("--entrypoint", cfg.Entrypoint[0])
		trailing = append(trailing, cfg.Entrypoint[1:]...)
	}
	trailing = append(trailing, cfg.Cmd...)

	add(imageRef)
	add(trailing...)
	return createPlan{createArgs: args, connects: connects}
}

func publishSpec(b inspectPortBinding, containerPort string) string {
	switch {
	case b.HostIP != "":
		return b.HostIP + ":" + b.HostPort + ":" + containerPort
	case b.HostPort != "":
		return b.HostPort + ":" + containerPort
	default:
		return containerPort
	}
}

func mountSpec(m inspectMount) string {
	parts := []string{"type=" + m.Type}
	if m.Source != "" {
		parts = append(parts, "source="+m.Source)
	}
	parts = append(parts, "target="+m.Target)
	if m.ReadOnly {
		parts = append(parts, "readonly")
	}
	return strings.Join(parts, ",")
}

func restartPolicy(name string, maxRetries int) string {
	switch name {
	case "", "no":
		return ""
	case "on-failure":
		if maxRetries > 0 {
			return "on-failure:" + strconv.Itoa(maxRetries)
		}
	}
	return name
}

func deviceSpec(d inspectDevice) string {
	spec := d.PathOnHost
	if d.PathInContainer != "" {
		spec += ":" + d.PathInContainer
		if d.CgroupPermissions != "" {
			spec += ":" + d.CgroupPermissions
		}
	}
	return spec
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func isShortIDOf(hostname, id string) bool { return id != "" && hostname == shortID(id) }

func filterOut(values []string, drop string) []string {
	var kept []string
	for _, v := range values {
		if v != drop {
			kept = append(kept, v)
		}
	}
	return kept
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
