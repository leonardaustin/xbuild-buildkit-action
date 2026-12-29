// The runner pipes the root-owned cache environment to stdin. Only the
// short-lived Docker client receives the vended AWS credentials.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"time"
)

var helperArch = runtime.GOARCH

var bucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
var reservedBucket = regexp.MustCompile(`^(xn--|sthree-|amzn-s3-demo-)|(-s3alias|--ol-s3|\.mrap|--x-s3|--table-s3)$|\.\.|^[0-9]+(\.[0-9]+){3}$`)
var regionName = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]$`)

var jobKey = regexp.MustCompile(`^[a-f0-9]{64}$`)
var number = regexp.MustCompile(`^[1-9][0-9]*$`)
var buildArgKey = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
var labelKey = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)
var prefix = regexp.MustCompile(`^buildkit/[a-zA-Z0-9_-][a-zA-Z0-9_.-]*/([1-9][0-9]*)/[1-9][0-9]*/$`)

type grant struct {
	Bucket string    `json:"bucket"`
	Region string    `json:"region"`
	Job    string    `json:"job_key"`
	Access string    `json:"access_key_id"`
	Secret string    `json:"secret_access_key"`
	Token  string    `json:"session_token"`
	Read   []string  `json:"read_prefixes"`
	Write  *string   `json:"write_prefix"`
	Reason string    `json:"read_only_reason"`
	Expiry time.Time `json:"expiration"`
	Used   int64     `json:"used_bytes_at_least"`
	Limit  int64     `json:"limit_bytes"`
}

var escapeCommand = strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A")

func cacheSize(n int64) string {
	const gib = 1 << 30
	return fmt.Sprintf("%d.%d", n/gib, (n%gib)*10/gib)
}

func (g grant) reportRefusal(out io.Writer, cold bool) {
	prefix := "XBuild didn't save this build's Docker layers."
	if cold {
		prefix = "This build won't read or save Docker layers."
	}
	level, message := "notice", ""
	switch g.Reason {
	case "repo_limit", "workspace_limit", "quota":
		level = "warning"
		owner := map[string]string{"repo_limit": "repository's", "workspace_limit": "workspace's", "quota": "repository or workspace"}[g.Reason]
		message = "The " + owner + " cache is full"
		if g.Reason == "workspace_limit" && g.Limit > 0 {
			message += fmt.Sprintf(" (limit %s GiB).", strings.TrimSuffix(cacheSize(g.Limit), ".0"))
			break
		}
		if g.Reason == "repo_limit" && g.Limit > 0 && g.Used >= g.Limit {
			message += fmt.Sprintf(" (at least %s GiB used, limit %s GiB)", cacheSize(g.Used), strings.TrimSuffix(cacheSize(g.Limit), ".0"))
		}
		message += ". Saving resumes when space is available."
	case "branch":
		message = "This branch or pull request can only read the cache. Push to the default branch to save layers."
	case "non_ancestor":
		message = "This commit isn't in the default branch's history."
	case "event":
		message = "This workflow event can only read the cache."
	case "fork":
		message = "Forks have no cache access."
	case "settings":
		message = "Repository or workflow settings prevent saving."
		if cold {
			message = "Cache access is disabled for this repository or workflow."
		}
	case "installation":
		message = "Cache saving is disabled for this installation."
		if cold {
			message = "Caching is disabled for this installation."
		}
	case "check_failed", "scan_config", "scan_client", "incomplete_page", "pagination", "invalid_object", "timeout", "page_limit":
		level, message = "warning", "XBuild couldn't finish the cache checks. Try again later."
	case "":
		message = "The cache is read-only."
	case "denied":
		message = "Cache access is unavailable for this run."
	}
	if message != "" {
		message = " " + message
	}
	_, _ = fmt.Fprintf(out, "::%s::%s\n", level, escapeCommand.Replace(prefix+message))
}

type vendStatus int

const (
	noGrantFile vendStatus = iota
	grantFailed
	grantDenied
	grantReady
)

func vend(in io.Reader, transport http.RoundTripper) (grant, vendStatus) {
	raw, err := io.ReadAll(io.LimitReader(in, 8193))
	if err != nil || len(raw) > 8192 {
		return grant{}, noGrantFile
	}
	fields := map[string]string{"XIT_CONTROL_PLANE": "", "XIT_SLOT": "", "XIT_CACHE_TOKEN": ""}
	for line := range strings.SplitSeq(strings.TrimSuffix(string(raw), "\n"), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if old, known := fields[k]; !ok || !known || old != "" || v == "" {
			return grant{}, noGrantFile
		}
		fields[k] = v
	}
	u, err := url.Parse(fields["XIT_CONTROL_PLANE"])
	token := fields["XIT_CACHE_TOKEN"]
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		u.ForceQuery || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") ||
		token == "" || fields["XIT_SLOT"] == "" {
		return grant{}, noGrantFile
	}
	run, attempt := os.Getenv("GITHUB_RUN_ID"), os.Getenv("GITHUB_RUN_ATTEMPT")
	if !number.MatchString(run) || !number.MatchString(attempt) {
		return grant{}, grantFailed
	}
	data, _ := json.Marshal(map[string]string{"slot_id": fields["XIT_SLOT"], "run_id": run, "run_attempt": attempt, "purpose": "buildkit"})
	req, err := http.NewRequest("POST", u.JoinPath("runner/cache/v1/credentials").String(), bytes.NewReader(data))
	if err != nil {
		return grant{}, grantFailed
	}
	req.Header.Set("X-Xit-Cache-Token", token)
	req.Header.Set("Content-Type", "application/json")
	client := http.Client{Transport: transport, Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return grant{}, grantFailed
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err = io.ReadAll(io.LimitReader(resp.Body, 32769))
	if err != nil || len(raw) > 32768 {
		return grant{}, grantFailed
	}
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusServiceUnavailable {
		// Older servers return an empty 403 for forks and disabled caches.
		var denial struct {
			Reason string `json:"read_only_reason"`
		}
		if len(raw) == 0 && resp.StatusCode == http.StatusForbidden {
			return grant{Reason: "denied"}, grantDenied
		}
		if json.Unmarshal(raw, &denial) != nil || denial.Reason == "" {
			return grant{}, grantFailed
		}
		return grant{Reason: denial.Reason}, grantDenied
	}
	var g grant
	if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &g) != nil ||
		!bucketName.MatchString(g.Bucket) || reservedBucket.MatchString(g.Bucket) || !regionName.MatchString(g.Region) ||
		!jobKey.MatchString(g.Job) ||
		g.Access == "" || g.Secret == "" || g.Token == "" || g.Write == nil || len(g.Read) != 1 {
		return grant{}, grantFailed
	}
	match := prefix.FindStringSubmatch(g.Read[0])
	if match == nil || match[1] != os.Getenv("GITHUB_REPOSITORY_ID") ||
		(*g.Write != "" && (*g.Write != g.Read[0] || g.Reason != "")) {
		return grant{}, grantFailed
	}
	return g, grantReady
}

var step = regexp.MustCompile(`^(#[0-9]+) (.*)$`)

func imported(out []byte) bool {
	manifests := map[string]bool{}
	for line := range strings.SplitSeq(string(out), "\n") {
		m := step.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		id, status := m[1], m[2]
		switch {
		case strings.HasPrefix(status, "importing cache manifest from "):
			manifests[id] = true
		case manifests[id] && strings.HasPrefix(status, "DONE "):
			return true
		}
	}
	return false
}

func (g grant) leaked(out []byte) bool {
	for _, v := range []string{g.Access, g.Secret, g.Token} {
		if v != "" && (bytes.Contains(out, []byte(v)) || bytes.Contains(out, []byte(url.QueryEscape(v)))) {
			return true
		}
	}
	return false
}

// Both Docker streams share this writer. Check complete lines before logging
// so a credential split across writes cannot escape. Retain progress for metrics.
type buildLog struct {
	dst  io.Writer
	g    grant
	buf  bytes.Buffer
	sent int
}

func (l *buildLog) Write(p []byte) (int, error) {
	start := l.buf.Len()
	l.buf.Write(p)
	if i := bytes.LastIndexByte(p, '\n'); i >= 0 {
		l.flush(start + i + 1)
	}
	return len(p), nil
}

func (l *buildLog) flush(end int) {
	lines := l.buf.Bytes()[l.sent:end]
	for line := range bytes.SplitAfterSeq(lines, []byte("\n")) {
		if l.g.leaked(line) {
			continue
		}
		if l.g.Bucket != "" && (bytes.Contains(line, []byte(l.g.Bucket)) || bytes.Contains(line, []byte("type=s3,"))) {
			continue
		}
		_, _ = l.dst.Write(line)
	}
	l.sent = end
}

func cacheName(parts ...string) string {
	id := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return fmt.Sprintf("layers-%x", id[:8])
}

func execute(in io.Reader, stdout io.Writer, transport http.RoundTripper, now func() time.Time) string {
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
	args := []string{"buildx", "build", "--builder", os.Getenv("BUILDER"), "--load", "--progress=plain"}
	for _, key := range []string{"DOCKER_CONFIG", "DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH"} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	tag := os.Getenv("IMAGE_TAG")
	if tag == "" || strings.HasPrefix(tag, "-") {
		return "invalid tag"
	}
	args = append(args, "-t", tag)
	platform, buildArgs := os.Getenv("BUILD_PLATFORM"), os.Getenv("BUILD_ARGS")
	if strings.HasPrefix(platform, "-") {
		return "invalid platform"
	}
	if platform != "" {
		args = append(args, "--platform", platform)
	}
	if buildArgs != "" {
		for i, line := range strings.Split(strings.TrimSuffix(buildArgs, "\n"), "\n") {
			line = strings.TrimSuffix(line, "\r")
			key, _, ok := strings.Cut(line, "=")
			if !ok || !buildArgKey.MatchString(key) {
				return fmt.Sprintf("build-args line %d must be KEY=VALUE with a valid environment variable name", i+1)
			}
			args = append(args, "--build-arg", line)
		}
	}
	if labels := os.Getenv("BUILD_LABELS"); labels != "" {
		for i, line := range strings.Split(strings.TrimSuffix(labels, "\n"), "\n") {
			line = strings.TrimSuffix(line, "\r")
			key, _, ok := strings.Cut(line, "=")
			if !ok || !labelKey.MatchString(key) {
				return fmt.Sprintf("labels line %d must be KEY=VALUE with a valid label key", i+1)
			}
			args = append(args, "--label", line)
		}
	}
	var g grant
	const minLifetime = 22 * time.Minute
	plainArgs, plainEnv := args, env
	const coldWarning = "::warning::XBuild couldn't get usable cache access. This build won't read or save Docker layers."
	v, status := vend(in, transport)
	switch {
	case status == grantFailed || (status == grantReady && v.Expiry.Sub(now()) < minLifetime):
		_, _ = fmt.Fprintln(stdout, coldWarning)
	case status == grantDenied:
		v.reportRefusal(stdout, true)
	case status == grantReady:
		g = v
		env = append(env, "AWS_EC2_METADATA_DISABLED=true", "AWS_MAX_ATTEMPTS=1", "AWS_CONFIG_FILE=/dev/null", "AWS_SHARED_CREDENTIALS_FILE=/dev/null")
		env = append(env, "AWS_ACCESS_KEY_ID="+g.Access, "AWS_SECRET_ACCESS_KEY="+g.Secret, "AWS_SESSION_TOKEN="+g.Token)
		spec := "type=s3,region=" + g.Region + ",bucket=" + g.Bucket + ",prefix=" + g.Read[0] + ",name="
		image, _, _ := strings.Cut(tag, "@")
		if colon := strings.LastIndexByte(image, ':'); colon > strings.LastIndexByte(image, '/') {
			image = image[:colon]
		}
		workflow := os.Getenv("GITHUB_WORKFLOW")
		if platform == "" {
			platform = "linux/" + helperArch
		}
		own := cacheName(workflow, os.Getenv("GITHUB_JOB"), image, platform)
		// Other jobs read this one, so a pull request can reuse layers from a differently named job on main.
		// The last trusted job to finish replaces it. Each job's own cache stays intact.
		shared := cacheName(workflow, image, platform)
		// BuildKit imports only the first name in a spec but exports to all of them.
		args = append(args, "--cache-from", spec+own, "--cache-from", spec+shared)
		if *g.Write != "" {
			args = append(args, "--cache-to", spec+own+";"+shared+",mode=max,ignore-error=true")
		}
		// Recheck immediately before launch in case the clock advanced.
		if g.Expiry.Sub(now()) < minLifetime {
			args, env, g = plainArgs, plainEnv, grant{}
			_, _ = fmt.Fprintln(stdout, coldWarning)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", append(args, "--", os.Getenv("CTX"))...)
	cmd.Env = env
	start := time.Now()
	log := &buildLog{dst: stdout, g: g}
	cmd.Stdout, cmd.Stderr = log, log
	err := cmd.Run()
	log.flush(log.buf.Len())
	out := log.buf.Bytes()
	elapsed := time.Since(start).Milliseconds()
	if g.leaked(out) {
		return "leak"
	}
	if err != nil && len(g.Read) != 0 {
		_, _ = fmt.Fprintln(stdout, "\n::warning::The cached build failed. The retry won't read or save Docker layers.")
		return "cache_fallback"
	}
	if err != nil {
		return "solve"
	}
	if g.Write != nil && *g.Write == "" {
		_, _ = fmt.Fprintln(stdout)
		g.reportRefusal(stdout, false)
	}
	hits := regexp.MustCompile(`(?m)^#[0-9]+ CACHED$`).FindAllIndex(out, -1)
	if _, err := fmt.Fprintf(stdout, "imported=%t cached_steps=%d solve_ms=%d\n", imported(out), len(hits), elapsed); err != nil {
		return "write build summary"
	}
	return ""
}

func run(in io.Reader, stdout, stderr io.Writer, transport http.RoundTripper, now func() time.Time) int {
	reason := execute(in, stdout, transport, now)
	if reason != "" {
		_, _ = fmt.Fprintln(stderr, "s3cache:", reason)
		if reason == "cache_fallback" {
			return 75 // run.sh owns builder teardown and the single cold retry.
		}
		return 1
	}
	return 0
}

func main() { os.Exit(run(os.Stdin, os.Stdout, os.Stderr, nil, time.Now)) }
