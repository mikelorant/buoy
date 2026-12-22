package runtime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

const noneValue = "<none>"

// cliRuntime drives a Docker-compatible CLI (docker or podman).
type cliRuntime struct {
	kind             RuntimeKind
	bin              string
	runner           CommandRunner
	now              func() time.Time
	dockerPullStream func(ctx context.Context, ref string) (io.ReadCloser, error)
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

// FormatBytes formats a byte count using Docker's 3-significant-figure SI
// formatting (B, kB, MB, GB, TB with base 1000).
func FormatBytes(n int64) string {
	if n < 0 {
		return "0B"
	}
	if n < 1000 {
		return fmt.Sprintf("%dB", n)
	}

	units := []struct {
		suffix string
		div    int64
	}{
		{"kB", 1_000},
		{"MB", 1_000_000},
		{"GB", 1_000_000_000},
		{"TB", 1_000_000_000_000},
	}

	idx := 0
	for idx+1 < len(units) && n >= units[idx+1].div {
		idx++
	}

	v := float64(n) / float64(units[idx].div)
	var s string
	switch {
	case v < 10:
		s = strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.2f", v), "0"), ".")
	case v < 100:
		s = strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.1f", v), "0"), ".")
	default:
		s = fmt.Sprintf("%.0f", v)
		if s == "1000" && idx+1 < len(units) {
			idx++
			s = "1"
		}
	}
	return s + units[idx].suffix
}

var imageSizeRegex = regexp.MustCompile(`^(\d+(?:\.\d+)?)\s*([a-zA-Z]*)$`)

// ParseImageSize parses a formatted image size string (e.g. "8.66MB",
// "1.54GB", "234kB", "512B", "1.2TB") or raw integer byte count into bytes.
func ParseImageSize(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	m := imageSizeRegex.FindStringSubmatch(s)
	if m == nil {
		return 0, false
	}
	if m[2] == "" {
		if strings.Contains(m[1], ".") {
			return 0, false
		}
		n, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil {
			return 0, false
		}
		return n, true
	}
	return scaleBytes(m[1], m[2])
}

// formatImageSize formats a raw Docker size string (passed through trimmed)
// or Podman integer byte count (formatted with FormatBytes).
func formatImageSize(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return raw
	}
	return FormatBytes(n)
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

	type imageKey struct {
		id  string
		ref string
	}
	seen := make(map[imageKey]int)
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
			key := imageKey{id: rec.ID, ref: ref}
			if idx, ok := seen[key]; ok {
				images[idx].RepoDigests = mergeDigests(images[idx].RepoDigests, digests)
				continue
			}
			repo, tag := splitRef(ref)
			seen[key] = len(images)
			images = append(images, LocalImage{
				ID:          rec.ID,
				Reference:   ref,
				Repository:  repo,
				Tag:         tag,
				RepoDigests: mergeDigests(nil, digests),
				Created:     created,
				Size:        size,
			})
		}
	}
	return images, nil
}

func mergeDigests(dst, src []string) []string {
	for _, d := range src {
		if d == "" || slices.Contains(dst, d) {
			continue
		}
		dst = append(dst, d)
	}
	return dst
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
	return r.PullImageWithProgress(ctx, ref, nil)
}

// DeleteImage removes ref from the local runtime.
func (r *cliRuntime) DeleteImage(ctx context.Context, ref string) error {
	if strings.TrimSpace(ref) == "" {
		return fmt.Errorf("empty image reference")
	}
	_, err := r.run(ctx, "rmi", ref)
	return err
}

// PullImageWithProgress pulls ref from its registry and invokes onProgress as
// layers are downloaded and extracted. When onProgress is nil, it runs a plain
// `<bin> pull <ref>`.
func (r *cliRuntime) PullImageWithProgress(ctx context.Context, ref string, onProgress func(PullProgress)) error {
	if onProgress == nil {
		_, err := r.run(ctx, "pull", ref)
		return err
	}

	if r.kind == KindDocker {
		streamFn := r.dockerPullStream
		if streamFn == nil && isDefaultExecRunner(r.runner) {
			streamFn = openDockerPullStream
		}
		if streamFn != nil {
			rc, err := streamFn(ctx, ref)
			if err == nil {
				defer rc.Close()
				return parseDockerPullStream(rc, ref, onProgress)
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}
	}

	if sr, ok := r.runner.(StreamingRunner); ok {
		tracker := newPullProgressTracker(ref, onProgress)
		if err := sr.Stream(ctx, tracker.parseCLIPullLine, r.bin, "pull", ref); err != nil {
			return fmt.Errorf("%s pull %s: %w", r.bin, ref, err)
		}
		return nil
	}

	_, err := r.run(ctx, "pull", ref)
	return err
}

func isDefaultExecRunner(r CommandRunner) bool {
	switch r.(type) {
	case execCommandRunner, *execCommandRunner:
		return true
	default:
		return false
	}
}

// ---------------------------------------------------------------------------
// Pull progress streaming & parsing
// ---------------------------------------------------------------------------

type layerState struct {
	current int64
	total   int64
	done    bool
}

type pullProgressTracker struct {
	ref        string
	layers     map[string]*layerState
	onProgress func(PullProgress)
}

func newPullProgressTracker(ref string, onProgress func(PullProgress)) *pullProgressTracker {
	return &pullProgressTracker{
		ref:        ref,
		layers:     make(map[string]*layerState),
		onProgress: onProgress,
	}
}

func (t *pullProgressTracker) getOrCreateLayer(id string) *layerState {
	l, ok := t.layers[id]
	if !ok {
		l = &layerState{}
		t.layers[id] = l
	}
	return l
}

func (t *pullProgressTracker) emit(layerID, status string, layer *layerState) {
	if t.onProgress == nil {
		return
	}
	var totalDownloaded, totalBytes int64
	var layersDone int
	for _, l := range t.layers {
		totalDownloaded += l.current
		totalBytes += l.total
		if l.done {
			layersDone++
		}
	}
	var layerCurrent, layerTotal int64
	if layer != nil {
		layerCurrent = layer.current
		layerTotal = layer.total
	}
	t.onProgress(PullProgress{
		ImageRef:          t.ref,
		LayerID:           layerID,
		Status:            status,
		LayerCurrentBytes: layerCurrent,
		LayerTotalBytes:   layerTotal,
		TotalDownloaded:   totalDownloaded,
		TotalBytes:        totalBytes,
		LayersDone:        layersDone,
		LayersTotal:       len(t.layers),
	})
}

type dockerPullEvent struct {
	Status         string `json:"status"`
	ID             string `json:"id"`
	ProgressDetail struct {
		Current int64 `json:"current"`
		Total   int64 `json:"total"`
	} `json:"progressDetail"`
	Error       string `json:"error"`
	ErrorDetail struct {
		Message string `json:"message"`
	} `json:"errorDetail"`
}

func parseDockerPullStream(r io.Reader, ref string, onProgress func(PullProgress)) error {
	tracker := newPullProgressTracker(ref, onProgress)
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var ev dockerPullEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			return fmt.Errorf("decode docker pull event: %w", err)
		}
		if ev.Error != "" {
			return errors.New(ev.Error)
		}
		if ev.ErrorDetail.Message != "" {
			return errors.New(ev.ErrorDetail.Message)
		}
		if ev.Status == "" && ev.ID == "" {
			continue
		}

		// "Pulling from <repo>" uses id for the tag rather than a layer.
		if ev.ID == "" || strings.HasPrefix(ev.Status, "Pulling from ") {
			tracker.emit(ev.ID, ev.Status, nil)
			continue
		}

		layer := tracker.getOrCreateLayer(ev.ID)
		if !layer.done {
			if ev.ProgressDetail.Total > 0 {
				layer.total = ev.ProgressDetail.Total
			}
			if ev.ProgressDetail.Current > 0 {
				layer.current = ev.ProgressDetail.Current
			}
		}
		if isDockerLayerDoneStatus(ev.Status) {
			layer.done = true
			if layer.total > 0 {
				layer.current = layer.total
			}
		}
		tracker.emit(ev.ID, ev.Status, layer)
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read docker pull stream: %w", err)
	}
	return nil
}

func isDockerLayerDoneStatus(status string) bool {
	switch status {
	case "Download complete", "Pull complete", "Already exists", "Verifying Checksum":
		return true
	default:
		return false
	}
}

var (
	ansiCSIRegex    = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)
	bracketBarRegex = regexp.MustCompile(`\[[^\]]*\]`)
	bytePairRegex   = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*([kmgt]?i?b?)\s*/\s*(\d+(?:\.\d+)?)\s*([kmgt]?i?b?)`)
)

func (t *pullProgressTracker) parseCLIPullLine(line string) {
	line = ansiCSIRegex.ReplaceAllString(line, "")
	line = strings.TrimSpace(line)
	if line == "" {
		return
	}

	// Podman: "Copying blob <id> ..."
	if strings.HasPrefix(line, "Copying blob ") {
		rest := strings.TrimSpace(strings.TrimPrefix(line, "Copying blob "))
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			return
		}
		id := fields[0]
		tail := strings.TrimSpace(strings.TrimPrefix(rest, id))
		layer := t.getOrCreateLayer(id)

		if cur, tot, ok := parseBytePair(tail); ok && !layer.done {
			layer.current = cur
			layer.total = tot
		}
		status := "Copying blob"
		switch {
		case isPodmanBlobSkipped(tail):
			status = "Already exists"
			layer.done = true
			if layer.total > 0 {
				layer.current = layer.total
			}
		case isPodmanBlobDone(tail):
			status = "done"
			layer.done = true
			if layer.total > 0 {
				layer.current = layer.total
			}
		}
		t.emit(id, status, layer)
		return
	}

	// Docker CLI: "<id>: <status ...>"
	idx := strings.Index(line, ": ")
	if idx <= 0 {
		return
	}
	id := strings.TrimSpace(line[:idx])
	rest := strings.TrimSpace(line[idx+2:])
	if id == "" || rest == "" {
		return
	}
	if id == "Digest" || id == "Status" || strings.HasPrefix(rest, "Pulling from ") {
		t.emit(id, rest, nil)
		return
	}

	status, isLayer := parseDockerCLIStatus(rest)
	if !isLayer {
		return
	}
	layer := t.getOrCreateLayer(id)
	if status == "Downloading" && !layer.done {
		if cur, tot, ok := parseBytePair(rest); ok {
			layer.current = cur
			layer.total = tot
		}
	}
	if isDockerLayerDoneStatus(status) {
		layer.done = true
		if layer.total > 0 {
			layer.current = layer.total
		}
	}
	t.emit(id, status, layer)
}

func isPodmanBlobDone(tail string) bool {
	for _, f := range strings.Fields(tail) {
		if f == "done" {
			return true
		}
	}
	return false
}

func isPodmanBlobSkipped(tail string) bool {
	lower := strings.ToLower(tail)
	return strings.Contains(lower, "skipped") || strings.Contains(lower, "already exists")
}

func parseDockerCLIStatus(rest string) (string, bool) {
	switch {
	case rest == "Pulling fs layer",
		rest == "Waiting",
		rest == "Verifying Checksum",
		rest == "Download complete",
		rest == "Pull complete",
		rest == "Already exists":
		return rest, true
	case strings.HasPrefix(rest, "Downloading"):
		return "Downloading", true
	case strings.HasPrefix(rest, "Extracting"):
		return "Extracting", true
	default:
		return "", false
	}
}

func parseBytePair(s string) (int64, int64, bool) {
	if pipe := strings.Index(s, "|"); pipe >= 0 {
		s = s[:pipe]
	}
	s = bracketBarRegex.ReplaceAllString(s, " ")
	m := bytePairRegex.FindStringSubmatch(s)
	if m == nil {
		return 0, 0, false
	}
	// Require at least one unit so plain ratios like "1/3" are ignored.
	if m[2] == "" && m[4] == "" {
		return 0, 0, false
	}
	cur, ok1 := scaleBytes(m[1], m[2])
	tot, ok2 := scaleBytes(m[3], m[4])
	if !ok1 || !ok2 {
		return 0, 0, false
	}
	return cur, tot, true
}

func scaleBytes(numStr, unit string) (int64, bool) {
	v, err := strconv.ParseFloat(numStr, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0, false
	}
	var mult float64
	switch strings.ToLower(strings.TrimSpace(unit)) {
	case "", "b", "bytes":
		mult = 1
	case "k", "kb":
		mult = 1000
	case "kib":
		mult = 1024
	case "m", "mb":
		mult = 1000 * 1000
	case "mib":
		mult = 1024 * 1024
	case "g", "gb":
		mult = 1000 * 1000 * 1000
	case "gib":
		mult = 1024 * 1024 * 1024
	case "t", "tb":
		mult = 1000 * 1000 * 1000 * 1000
	case "tib":
		mult = 1024 * 1024 * 1024 * 1024
	default:
		return 0, false
	}
	scaled := math.Round(v * mult)
	if math.IsInf(scaled, 0) || scaled > float64(math.MaxInt64) {
		return 0, false
	}
	return int64(scaled), true
}

func openDockerPullStream(ctx context.Context, ref string) (io.ReadCloser, error) {
	sockPath, err := dockerSocketPath()
	if err != nil {
		return nil, err
	}

	fromImage, tag := splitImageCreateParams(ref)
	q := url.Values{}
	q.Set("fromImage", fromImage)
	if tag != "" {
		q.Set("tag", tag)
	}
	reqURL := "http://docker/images/create?" + q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, nil)
	if err != nil {
		return nil, err
	}
	if auth := readDockerRegistryAuth(ref); auth != "" {
		req.Header.Set("X-Registry-Auth", auth)
	}

	dialer := &net.Dialer{Timeout: 5 * time.Second}
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, "unix", sockPath)
			},
		},
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("docker API /images/create returned status %d", resp.StatusCode)
	}
	return resp.Body, nil
}

func dockerSocketPath() (string, error) {
	if host := strings.TrimSpace(os.Getenv("DOCKER_HOST")); host != "" {
		if strings.HasPrefix(host, "unix://") {
			return strings.TrimPrefix(host, "unix://"), nil
		}
		return "", fmt.Errorf("unsupported DOCKER_HOST %q for unix socket", host)
	}
	return "/var/run/docker.sock", nil
}

func splitImageCreateParams(ref string) (fromImage, tag string) {
	ref = strings.TrimSpace(ref)
	if strings.Contains(ref, "@") {
		return ref, ""
	}
	repo, tag := splitRef(ref)
	if tag == "" {
		tag = "latest"
	}
	return repo, tag
}

func readDockerRegistryAuth(ref string) string {
	var configPath string
	if dir := strings.TrimSpace(os.Getenv("DOCKER_CONFIG")); dir != "" {
		configPath = filepath.Join(dir, "config.json")
	} else {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return ""
		}
		configPath = filepath.Join(home, ".docker", "config.json")
	}
	return readDockerRegistryAuthFromFile(configPath, ref)
}

func readDockerRegistryAuthFromFile(configPath, ref string) string {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return ""
	}
	var cfg struct {
		Auths map[string]struct {
			Auth     string `json:"auth"`
			Username string `json:"username"`
			Password string `json:"password"`
		} `json:"auths"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil || len(cfg.Auths) == 0 {
		return ""
	}

	target := registryHostForRef(ref)
	// Sort keys for deterministic selection when multiple aliases exist.
	for _, key := range sortedKeys(cfg.Auths) {
		entry := cfg.Auths[key]
		if entry.Auth == "" && entry.Username == "" && entry.Password == "" {
			continue
		}
		host := normalizeAuthHost(key)
		if !authHostMatches(host, target) {
			continue
		}
		payload := struct {
			Username      string `json:"username,omitempty"`
			Password      string `json:"password,omitempty"`
			Auth          string `json:"auth,omitempty"`
			ServerAddress string `json:"serveraddress,omitempty"`
		}{
			Username:      entry.Username,
			Password:      entry.Password,
			Auth:          entry.Auth,
			ServerAddress: key,
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			return ""
		}
		return base64.URLEncoding.EncodeToString(raw)
	}
	return ""
}

func registryHostForRef(ref string) string {
	ref = strings.TrimSpace(ref)
	if at := strings.Index(ref, "@"); at >= 0 {
		ref = ref[:at]
	}
	slash := strings.Index(ref, "/")
	if slash < 0 {
		return "index.docker.io"
	}
	first := ref[:slash]
	if strings.ContainsAny(first, ".:") || first == "localhost" {
		return first
	}
	return "index.docker.io"
}

func normalizeAuthHost(key string) string {
	h := strings.TrimSpace(key)
	h = strings.TrimPrefix(h, "https://")
	h = strings.TrimPrefix(h, "http://")
	if slash := strings.Index(h, "/"); slash >= 0 {
		h = h[:slash]
	}
	return h
}

func authHostMatches(authHost, targetHost string) bool {
	if authHost == targetHost {
		return true
	}
	if targetHost == "index.docker.io" || targetHost == "docker.io" || targetHost == "registry-1.docker.io" {
		return authHost == "index.docker.io" || authHost == "docker.io" || authHost == "registry-1.docker.io"
	}
	return false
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
