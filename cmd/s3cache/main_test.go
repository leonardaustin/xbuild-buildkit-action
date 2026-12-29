package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

const bucket, region = "example-layers", "xx-test-1"

func TestImportProgress(t *testing.T) {
	start := "#1 importing cache manifest from s3\n"
	if !imported([]byte(start+"#1 DONE 0.1s\n")) || imported([]byte(start+"#2 DONE 0.1s\n#1 ERROR\n")) {
		t.Fatal("manifest completion must match the import step")
	}
	if !imported([]byte(start + "#2 importing cache manifest from s3\n#1 DONE 0.1s\n#2 ERROR\n")) {
		t.Fatal("either of two manifests can complete the import")
	}
}

func TestBuildLog(t *testing.T) {
	var out bytes.Buffer
	log := &buildLog{dst: &out, g: grant{Token: "sentinel", Bucket: bucket}}
	_, _ = log.Write([]byte("progress\nsent"))
	if out.String() != "progress\n" {
		t.Fatal("expected immediate progress without partial line")
	}
	_, _ = log.Write([]byte("inel\n" + bucket + "\ntype=s3,region=xx-test-1\n"))
	if out.String() != "progress\n" {
		t.Fatal("sensitive output reached the job log")
	}
}

type noRequest struct{ t *testing.T }

func (n noRequest) RoundTrip(*http.Request) (*http.Response, error) {
	n.t.Error("unexpected grant request")
	return nil, http.ErrNotSupported
}

func TestInvalidGrant(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	t.Setenv("GITHUB_RUN_ID", "42")
	t.Setenv("GITHUB_RUN_ATTEMPT", "1")
	t.Setenv("GITHUB_REPOSITORY_ID", "17")
	const origin = "XIT_CONTROL_PLANE=https://example.test\n"
	const slot, token = "XIT_SLOT=slot\n", "XIT_CACHE_TOKEN=sentinel-vend\n"
	bad := []string{slot + token, origin + token, origin + slot}
	for _, endpoint := range []string{"http://example.test", "https://user@example.test", "https://example.test?q",
		"https://example.test?", "https://example.test#frag", "https://", "https://example.test/subpath"} {
		bad = append(bad, "XIT_CONTROL_PLANE="+endpoint+"\n"+slot+token)
	}
	for i, input := range bad {
		if _, status := vend(strings.NewReader(input), noRequest{t}); status == grantReady {
			t.Errorf("accepted invalid grant file %d", i)
		}
	}
	for _, pair := range [][2]string{{"", ""}, {"--push", ""}, {"app:ci", "--push"}} {
		t.Setenv("IMAGE_TAG", pair[0])
		t.Setenv("BUILD_PLATFORM", pair[1])
		if run(strings.NewReader(origin+slot+token), io.Discard, io.Discard, noRequest{t}, time.Now) != 1 {
			t.Error("invalid build input must fail without retry")
		}
	}
	const p = "buildkit/org/17/3/"
	fields := map[string]any{"bucket": bucket, "region": region, "job_key": strings.Repeat("a", 64),
		"access_key_id": "sentinel-A", "secret_access_key": "sentinel-S", "session_token": "sentinel-T",
		"read_prefixes": []string{p}, "write_prefix": p, "expiration": time.Now().Add(time.Hour)}
	accepts := func(extra string) bool {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(fields)
		}))
		defer srv.Close()
		input := "XIT_CONTROL_PLANE=" + srv.URL + "\nXIT_SLOT=slot\nXIT_CACHE_TOKEN=sentinel-vend\n"
		_, status := vend(strings.NewReader(input+extra), srv.Client().Transport)
		return status == grantReady
	}
	if !accepts("") {
		t.Fatal("valid grant rejected")
	}
	for _, extra := range []string{"OTHER=value", "XIT_SLOT=duplicate", "\n", strings.Repeat("x", 8193)} {
		if accepts(extra) {
			t.Error("invalid grant file accepted")
		}
	}
	for key, invalid := range map[string][]any{
		"bucket":  {"", "xy", "-layers", "a..b", "a.b-", "127.0.0.1", "a=b", "a b", "A-b", "a\tb", strings.Repeat("z", 64)},
		"region":  {"", "xx-1", "XX-test-1", "xx-test-10", "xx-test-1,foo", "xx-test-1=", "xx-test-1 ", "xx-test-1\x00"},
		"job_key": {"", strings.Repeat("g", 64)}, "access_key_id": {""}, "secret_access_key": {""}, "session_token": {""},
		"read_prefixes": {[]string{}, []string{p, p}, []string{"buildkit/org/18/3/"}, []string{"buildkit/org/17/03/"}},
		"write_prefix":  {nil, p + "other/"}, "read_only_reason": {"quota"},
	} {
		if key == "read_prefixes" {
			fields["write_prefix"] = ""
		}
		old := fields[key]
		for i, value := range invalid {
			fields[key] = value
			if accepts("") {
				t.Errorf("accepted malformed %s case %d", key, i)
			}
		}
		fields[key] = old
		fields["write_prefix"] = p
	}
}

func TestBuild(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GITHUB_WORKFLOW", "ci")
	t.Setenv("GITHUB_JOB", "image")
	t.Setenv("BUILD_PLATFORM", "linux/amd64")
	for k, v := range map[string]string{
		"PATH": dir + ":/bin:/usr/bin", "HOME": dir,
		"GITHUB_REPOSITORY_ID": "17", "GITHUB_RUN_ATTEMPT": "2", "GITHUB_RUN_ID": "42",
		"AWS_ACCESS_KEY_ID": "ambient", "AWS_SECRET_ACCESS_KEY": "ambient", "AWS_SESSION_TOKEN": "ambient",
		"CTX": "/app path", "BUILDER": "xb",
	} {
		t.Setenv(k, v)
	}
	const docker = `#!/bin/bash -e
case "$*" in
  *--cache-from*) test "$AWS_EC2_METADATA_DISABLED" = true
    for arg in "$@"; do
      if [[ $arg == type=s3,* ]]; then echo "$arg" >&2; fi
    done
    test "$AWS_ACCESS_KEY_ID:$AWS_SECRET_ACCESS_KEY:$AWS_SESSION_TOKEN" = sentinel-A:sentinel-S:sentinel-T;;
  *) if env | grep -q '^AWS_'; then exit 1; fi;;
esac
printf '%s\n' "$@" >> "$HOME/args"
sleep .01
echo '#1 CACHED'
echo 'build diagnostic' >&2
if test -e "$HOME/leak"; then printf %s "$AWS_SESSION_TOKEN" >&2; fi
`
	if err := os.WriteFile(dir+"/docker", []byte(docker), 0700); err != nil {
		t.Fatal(err)
	}
	const p = "buildkit/org/17/3/"
	// The cache names that ignore the job, by the job's own name.
	shared := map[string]string{"8c3ca7650757adc5": "6dcd310dc2575760", "7929ea2918925e13": "fad152f140adee0c",
		"08bd03438d369020": "39314721b6eddf4d", "04ae5f25c3950e68": "96df4eafcf02e109"}

	for _, fixture := range []struct{ name, image, cacheSuffix string }{
		{name: "write"},
		{name: "write-other-build-args"},
		{name: "destination"},
		{name: "invalid-bucket"},
		{name: "invalid-region"},
		{name: "redirect"},
		{name: "write-other-revision"},
		{name: "write-tag-first", image: "api:abc123", cacheSuffix: "7929ea2918925e13"},
		{name: "write-tag-second", image: "api:def456", cacheSuffix: "7929ea2918925e13"},
		{name: "write-other-image", image: "other-api:abc123", cacheSuffix: "08bd03438d369020"},
		{name: "write-registry-port", image: "host:5000/app", cacheSuffix: "04ae5f25c3950e68"},
		{name: "write-registry-port-tag", image: "host:5000/app:tag", cacheSuffix: "04ae5f25c3950e68"},
		{name: "write-tag-and-digest", image: "host:5000/app:tag@sha256:" + strings.Repeat("a", 64), cacheSuffix: "04ae5f25c3950e68"},
		{name: "read"},
		{name: "quota"},
		{name: "missing"},
		{name: "denied"},
		{name: "400"}, {name: "401"}, {name: "500"}, {name: "503"},
		{name: "malformed"}, {name: "bad-denial"}, {name: "oversized"}, {name: "timeout"},
		{name: "invalid"},
		{name: "short"},
		{name: "clock-step"},
		{name: "expires-during-build"},
		{name: "leak"},
	} {
		test := fixture.name
		t.Run(test, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			image, cacheSuffix := fixture.image, fixture.cacheSuffix
			if image == "" {
				image, cacheSuffix = "app:ci", "8c3ca7650757adc5"
			}
			t.Setenv("IMAGE_TAG", image)

			// Both builds must forward their own arguments and use the same cache.
			buildArg := "XIT_BUILD_SHA=abc123"
			if test == "write-other-build-args" {
				buildArg = "XIT_BUILD_SHA=def456"
			}
			t.Setenv("BUILD_ARGS", buildArg+"\nLABEL=two words=ok")
			label := "org.opencontainers.image.revision=abc"
			if test == "write-other-revision" {
				label = "org.opencontainers.image.revision=def"
			}
			t.Setenv("BUILD_LABELS", label)
			clock := time.Now
			write := p
			g := grant{bucket, region, strings.Repeat("a", 64), "sentinel-A", "sentinel-S", "sentinel-T", []string{p}, &write, "", time.Now().Add(25 * time.Minute), 0, 0}
			if test == "destination" {
				g.Bucket, g.Region = "other.example-layers", "yy-test-zone-2"
			}
			spec := "type=s3,region=" + g.Region + ",bucket=" + g.Bucket + ",prefix=" + p + ",name=layers-" + cacheSuffix
			all := spec + ";layers-" + shared[cacheSuffix]
			sharedSpec := strings.Replace(spec, cacheSuffix, shared[cacheSuffix], 1)
			want := []string{"buildx", "build", "--builder", "xb", "--load", "--progress=plain", "-t", image,
				"--platform", "linux/amd64",
				"--build-arg", buildArg, "--build-arg", "LABEL=two words=ok",
				"--label", label}
			switch test {
			case "destination", "write", "write-other-build-args", "write-other-revision", "write-tag-first", "write-tag-second", "write-other-image",
				"write-registry-port", "write-registry-port-tag", "write-tag-and-digest", "expires-during-build", "leak":
				want = append(want, "--cache-from", spec, "--cache-from", sharedSpec, "--cache-to", all+",mode=max,ignore-error=true")
				if test == "expires-during-build" {
					now := g.Expiry.Add(-45 * time.Minute)
					clock = func() time.Time {
						at := now
						now = now.Add(23 * time.Minute)
						return at
					}
				}
				if test == "leak" {
					if err := os.WriteFile(home+"/leak", nil, 0600); err != nil {
						t.Fatal(err)
					}
				}
			case "read", "quota":
				write = ""
				if test == "quota" {
					g.Reason = "quota"
				}
				want = append(want, "--cache-from", spec, "--cache-from", sharedSpec)
			case "invalid-bucket":
				g.Bucket += ",name=other"
			case "invalid-region":
				g.Region += "\n"
			case "invalid":
				write += "sibling/"
			case "short":
				g.Expiry = time.Now()
			case "clock-step":
				now := g.Expiry.Add(-1320 * time.Second)
				clock = func() time.Time {
					at := now
					now = now.Add(time.Second)
					return at
				}
			}
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]string
				if r.URL.Path != "/runner/cache/v1/credentials" || r.Header.Get("X-Xit-Cache-Token") != "sentinel-vend" || r.Method != "POST" {
					t.Error("unexpected request")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if json.NewDecoder(r.Body).Decode(&body) != nil || body["slot_id"] != "slot" || body["run_id"] != "42" || body["run_attempt"] != "2" || body["purpose"] != "buildkit" {
					t.Error("bad request")
				}
				if test == "redirect" {
					http.Redirect(w, r, "/unexpected", http.StatusTemporaryRedirect)
					return
				}
				if test == "denied" {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				switch test {
				case "400", "401", "500":
					http.Error(w, "sentinel\r\n::error::injected", map[string]int{"400": 400, "401": 401, "500": 500}[test])
					return
				case "503":
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				case "bad-denial":
					http.Error(w, "sentinel\r\n::error::injected", http.StatusForbidden)
					return
				case "oversized":
					_, _ = io.WriteString(w, strings.Repeat(" ", 32769))
					return
				case "malformed":
					_, _ = io.WriteString(w, "sentinel\r\n::error::injected")
					return
				case "timeout":
					<-r.Context().Done()
					return
				}
				if err := json.NewEncoder(w).Encode(g); err != nil {
					t.Error(err)
				}
			}))
			defer srv.Close()
			input := "XIT_CONTROL_PLANE=" + srv.URL + "\nXIT_SLOT=slot\nXIT_CACHE_TOKEN=sentinel-vend\n"
			if test == "missing" {
				input = ""
			}
			var output bytes.Buffer
			start := time.Now()
			code := run(strings.NewReader(input), &output, &output, srv.Client().Transport, clock)
			if test == "timeout" && time.Since(start) < 4500*time.Millisecond {
				t.Error("client timed out too early")
			}
			switch test {
			case "400", "401", "500", "503", "malformed", "bad-denial", "oversized", "timeout", "redirect", "invalid", "invalid-bucket", "invalid-region", "short", "clock-step":
				if strings.Count(output.String(), "::") != 2 || !strings.Contains(output.String(), "::warning::") || !strings.Contains(output.String(), "read or save Docker layers") {
					t.Error("expected one cold build warning")
				}
			case "missing":
				if strings.Contains(output.String(), "::") {
					t.Error("empty input should stay quiet")
				}
			}
			if strings.Contains(output.String(), "example-layers") || strings.Contains(output.String(), "type=s3") || strings.Contains(output.String(), "sentinel") || !strings.Contains(output.String(), "#1 CACHED") || !strings.Contains(output.String(), "build diagnostic") {
				t.Fatal("unsafe or missing build output")
			}
			if test == "leak" {
				if code != 1 || !strings.Contains(output.String(), "s3cache: leak") {
					t.Fatal("expected leak rejection")
				}
				return
			}
			if strings.HasPrefix(test, "write") && strings.Contains(output.String(), "::") {
				t.Fatal("unexpected annotation on a writable grant")
			}
			if code != 0 || !regexp.MustCompile(`(?m)^imported=false cached_steps=1 solve_ms=[0-9]+\n$`).Match(output.Bytes()) {
				t.Fatal("unexpected build status or telemetry")
			}
			args, err := os.ReadFile(home + "/args")
			if err != nil || string(args) != strings.Join(append(want, "--", "/app path"), "\n")+"\n" {
				t.Fatal("wrong build arguments")
			}
		})
	}
}

// BuildKit writes every name in --cache-to but reads only the first name in each --cache-from.
func TestPullRequestReadsMainCache(t *testing.T) {
	const p = "buildkit/org/17/3/"
	build := func(t *testing.T, workflow, job, image, platform, write string) (reads, writes []string) {
		t.Helper()
		home := t.TempDir()
		if err := os.WriteFile(home+"/docker", []byte("#!/bin/bash -e\nprintf '%s\\n' \"$@\" > \"$HOME/args\"\n"), 0700); err != nil {
			t.Fatal(err)
		}
		for k, v := range map[string]string{
			"PATH": home + ":/bin:/usr/bin", "HOME": home, "GITHUB_WORKFLOW": workflow, "GITHUB_JOB": job,
			"IMAGE_TAG": image, "BUILD_PLATFORM": platform, "BUILD_ARGS": "", "BUILD_LABELS": "", "CTX": "/app", "BUILDER": "xb",
			"GITHUB_REPOSITORY_ID": "17", "GITHUB_RUN_ID": "42", "GITHUB_RUN_ATTEMPT": "1",
		} {
			t.Setenv(k, v)
		}
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(grant{bucket, region, strings.Repeat("a", 64), "sentinel-A", "sentinel-S", "sentinel-T",
				[]string{p}, &write, "", time.Now().Add(25 * time.Minute), 0, 0})
		}))
		defer srv.Close()
		in := strings.NewReader("XIT_CONTROL_PLANE=" + srv.URL + "\nXIT_SLOT=slot\nXIT_CACHE_TOKEN=sentinel-vend\n")
		if code := run(in, io.Discard, io.Discard, srv.Client().Transport, time.Now); code != 0 {
			t.Fatalf("build exited %d", code)
		}
		raw, err := os.ReadFile(home + "/args")
		if err != nil {
			t.Fatal(err)
		}
		args := strings.Split(string(raw), "\n")
		if platform == "" && slices.Contains(args, "--platform") {
			t.Error("empty platform must leave Docker's default unchanged")
		}
		for i, arg := range args {
			if arg != "--cache-from" && arg != "--cache-to" {
				continue
			}
			for field := range strings.SplitSeq(args[i+1], ",") {
				names, ok := strings.CutPrefix(field, "name=")
				if !ok {
					continue
				}
				if arg == "--cache-to" {
					writes = append(writes, strings.Split(names, ";")...)
				} else {
					first, _, _ := strings.Cut(names, ";")
					reads = append(reads, first)
				}
			}
		}
		return reads, writes
	}
	_, main := build(t, "ci", "release-image", "api:main", "linux/amd64", p)
	t.Run("native platform", func(t *testing.T) {
		original := helperArch
		defer func() { helperArch = original }()
		native := func(arch string) []string {
			helperArch = arch
			reads, writes := build(t, "ci", "release-image", "api:main", "", p)
			if len(writes) != 2 || !slices.Equal(reads, writes) {
				t.Fatalf("%s: reads %v, writes %v", arch, reads, writes)
			}
			return writes
		}
		amd, arm := native("amd64"), native("arm64")
		if slices.ContainsFunc(amd, func(name string) bool { return slices.Contains(arm, name) }) {
			t.Errorf("amd64 %v and arm64 %v share a cache", amd, arm)
		}
		if !slices.Equal(amd, native("amd64")) || !slices.Equal(arm, native("arm64")) {
			t.Error("native cache names changed between builds")
		}
		if !slices.Equal(amd, main) {
			t.Errorf("native amd64 %v differs from explicit linux/amd64 %v", amd, main)
		}
		if !slices.Equal(main, []string{"layers-c6c2f3c37bc514be", "layers-fad152f140adee0c"}) {
			t.Errorf("explicit linux/amd64 cache names changed: %v", main)
		}
	})
	if len(main) == 0 {
		t.Fatal("main must write its cache")
	}
	for _, tc := range []struct {
		name, workflow, job, image, platform string
		hit                                  bool
	}{
		{"same job", "ci", "release-image", "api:pr", "linux/amd64", true},
		{"other job", "ci", "verify-pr-image", "api:pr", "linux/amd64", true},
		{"other image", "ci", "verify-pr-image", "web:pr", "linux/amd64", false},
		{"other platform", "ci", "verify-pr-image", "api:pr", "linux/arm64", false},
		{"other workflow", "nightly", "verify-pr-image", "api:pr", "linux/amd64", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads, writes := build(t, tc.workflow, tc.job, tc.image, tc.platform, "")
			if len(reads) == 0 || len(writes) != 0 {
				t.Fatalf("a read-only grant must read and never write: reads %v, writes %v", reads, writes)
			}
			if hit := slices.ContainsFunc(reads, func(name string) bool { return slices.Contains(main, name) }); hit != tc.hit {
				t.Errorf("reads a cache main wrote = %t, want %t", hit, tc.hit)
			}
		})
	}
	// A second main job may replace the shared cache, but never the first job's own.
	_, other := build(t, "ci", "other-image", "api:main", "linux/amd64", p)
	own, _ := build(t, "ci", "release-image", "api:main", "linux/amd64", "")
	if !slices.ContainsFunc(own, func(name string) bool { return slices.Contains(main, name) && !slices.Contains(other, name) }) {
		t.Error("each job must keep a cache no other job writes")
	}
}

// Run the real image action and helper with only the HTTPS grant and Docker simulated.
func TestBuildFallback(t *testing.T) {
	if os.Getenv("S3CACHE_TEST_BINARY") != "" {
		p := "buildkit/org/17/3/"
		write := p
		if _, err := os.Stat(os.Getenv("HOME") + "/read-retry"); err == nil {
			write = ""
		}
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(grant{bucket, region, strings.Repeat("a", 64), "sentinel-A", "sentinel-S+", "sentinel-T", []string{p}, &write, "", time.Now().Add(25 * time.Minute), 0, 0})
		}))
		input, err := io.ReadAll(os.Stdin)
		if err != nil {
			t.Fatal(err)
		}
		if len(input) > 0 {
			input = append([]byte("XIT_CONTROL_PLANE="+srv.URL+"\n"), input...)
		}
		code := run(bytes.NewReader(input), os.Stdout, os.Stderr, srv.Client().Transport, time.Now)
		srv.Close()
		os.Exit(code)
	}
	const docker = `case "$2" in
  version) echo 'buildx v0.38.0 test';;
  create) mkdir "$HOME/$4";;
  inspect) printf 'Name: %s\nDriver: docker-container\n' "$3";;
  build)
    test -d "$HOME/$4"
    test "$DOCKER_CONFIG" = "$HOME/auth"
    test "$DOCKER_HOST|$DOCKER_CONTEXT|$DOCKER_TLS_VERIFY|$DOCKER_CERT_PATH" = 'unix:///test.sock|test|1|/cert path'
    test "${*:9:6}" = '--platform linux/amd64 --build-arg GO_VERSION=1.26.12 --build-arg LABEL=two words=ok'
    test "${14}" = 'LABEL=two words=ok'
    test "${15}" = --label
    test "${16}" = org.opencontainers.image.revision=abc
    echo "$4" >> "$HOME/solves"
    if [[ $* == *--cache-from* ]]; then
      test "$AWS_SESSION_TOKEN" = sentinel-T
      if test -e "$HOME/leak"; then echo "${AWS_SECRET_ACCESS_KEY/+/%2B}" >&2; fi
      echo 'cache diagnostic' >&2
      touch "$HOME/cached"
      exit 1
    fi
    [[ $* != *--cache-* && $* != *type=s3* ]] || exit 1
    if env | grep -q '^AWS_'; then exit 1; fi
    echo 'cold output'
    touch "$HOME/plain"
    sleep .01
    test ! -e "$HOME/both-fail";;
  history) test ! -e "$HOME/history-error"; if test -e "$HOME/retained"; then echo record; fi;;
  rm) rmdir "$HOME/$3";;
  *) exit 1;;
esac`
	for _, test := range []string{"retry", "read-retry", "both-fail", "retained", "history-error", "leak"} {
		t.Run(test, func(t *testing.T) {
			dir := t.TempDir()
			for name, script := range map[string]string{
				"docker":  docker,
				"sudo":    "echo XIT_SLOT=slot; echo XIT_CACHE_TOKEN=sentinel-vend",
				"s3cache": `exec "$S3CACHE_TEST_BINARY" -test.run '^TestBuildFallback$'`,
			} {
				if err := os.WriteFile(dir+"/"+name, []byte("#!/bin/bash -e\n"+script), 0700); err != nil {
					t.Fatal(err)
				}
			}
			if test != "retry" {
				if err := os.WriteFile(dir+"/"+test, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("bash", "../../run.sh", "image")
			cmd.Env = []string{
				"PATH=" + dir + ":/bin:/usr/bin", "HOME=" + dir, "S3CACHE_TEST_BINARY=" + os.Args[0],
				"KIT=test", "GITHUB_RUN_ID=42", "GITHUB_RUN_ATTEMPT=1", "WORK=" + dir, "DOCKER_CONFIG=" + dir + "/auth",
				"DOCKER_HOST=unix:///test.sock", "DOCKER_CONTEXT=test", "DOCKER_TLS_VERIFY=1", "DOCKER_CERT_PATH=/cert path",
				"GITHUB_REPOSITORY_ID=17", "CTX=/app", "IMAGE_TAG=app:ci", "AWS_ACCESS_KEY_ID=ambient",
				"BUILD_PLATFORM=linux/amd64", "BUILD_ARGS=GO_VERSION=1.26.12\nLABEL=two words=ok\n", "BUILD_LABELS=org.opencontainers.image.revision=abc",
			}
			out, err := cmd.CombinedOutput()
			if test == "leak" {
				raw, readErr := os.ReadFile(dir + "/solves")
				if cmd.ProcessState.ExitCode() != 1 || readErr != nil || len(strings.Fields(string(raw))) != 1 ||
					!bytes.Contains(out, []byte("s3cache: leak")) || bytes.Contains(out, []byte("sentinel")) || bytes.Contains(out, []byte("cache_fallback")) {
					t.Fatal("escaped credential must stop the action without logging or retrying")
				}
				return
			}
			if test == "retained" || test == "history-error" {
				raw, readErr := os.ReadFile(dir + "/solves")
				if err == nil || readErr != nil || len(strings.Fields(string(raw))) != 1 || !bytes.Contains(out, []byte("cache_fallback")) {
					t.Fatal("expected history check to stop retry")
				}
				return
			}
			if (err != nil) != (test == "both-fail") || bytes.Count(out, []byte("cache_fallback")) != 1 || bytes.Contains(out, []byte("sentinel")) ||
				!bytes.Contains(out, []byte("cache diagnostic")) || !bytes.Contains(out, []byte("cold output")) {
				t.Fatal("unexpected action result or diagnostics")
			}
			if bytes.Count(out, []byte("::")) != 2 || !bytes.Contains(out, []byte("::warning::")) || !bytes.Contains(out, []byte("retry")) {
				t.Error("expected exactly one warning for both attempts")
			}
			raw, err := os.ReadFile(dir + "/solves")
			if names := strings.Fields(string(raw)); err != nil || len(names) != 2 || names[0] == names[1] {
				t.Fatal("expected two distinct builders")
			}
			for _, builder := range strings.Fields(string(raw)) {
				if _, err := os.Stat(dir + "/" + builder); !os.IsNotExist(err) {
					t.Fatal("builder not removed")
				}
			}
			for _, name := range []string{"cached", "plain"} {
				if _, err := os.Stat(dir + "/" + name); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestCommandEscape(t *testing.T) {
	if got := escapeCommand.Replace("50%\r\n::error::%0A"); got != "50%25%0D%0A::error::%250A" {
		t.Fatal("unsafe command escaping")
	}
}

func TestWorkspaceUsageIgnored(t *testing.T) {
	// An older server can send a workspace total with the limit.
	var out bytes.Buffer
	grant{Reason: "workspace_limit", Used: 51 << 30, Limit: 50 << 30}.reportRefusal(&out, false)
	if out.String() != "::warning::XBuild didn't save this build's Docker layers. The workspace's cache is full (limit 50 GiB).\n" {
		t.Error("workspace message must include only the limit")
	}
}

func TestSaveRefusal(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("IMAGE_TAG", "test:ci")
	t.Setenv("GITHUB_REPOSITORY_ID", "17")
	t.Setenv("GITHUB_RUN_ID", "42")
	t.Setenv("GITHUB_RUN_ATTEMPT", "1")
	const docker = `#!/bin/bash
[[ "$*" != *--cache-to* ]] || exit 1
if [[ "$HOME" = */cold ]]; then
  [[ "$*" != *--cache-from* && -z "$AWS_ACCESS_KEY_ID" ]] || exit 1
else
  [[ "$*" = *--cache-from* ]] || exit 1
fi
echo '#1 importing cache manifest from s3'
echo '#1 DONE 0.1s'
`
	if err := os.WriteFile(dir+"/docker", []byte(docker), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		status              int
		reason, level, want string
	}{
		{200, "repo_limit", "warning", "repository"},
		{200, "workspace_limit", "warning", "workspace"},
		{200, "non_ancestor", "notice", "commit"},
		{200, "branch", "notice", "default branch"},
		{200, "settings", "notice", "settings prevent saving"},
		{403, "settings", "notice", "cache access is disabled for this repository or workflow"},
		{200, "event", "notice", "event"},
		{403, "installation", "notice", "caching is disabled for this installation"},
		{200, "installation", "notice", "cache saving is disabled for this installation"},
		{403, "fork", "notice", "fork"},
		{503, "check_failed", "warning", "try again"},
		{200, "check_failed", "warning", "try again"},
		{200, "quota", "warning", "full"},
		{200, "", "notice", "read-only"},
		{403, "", "notice", "unavailable"},
		{200, "sentinel%0A\r\n::error::injected", "notice", "didn't save"},
		{403, "sentinel%0A\r\n::error::injected", "notice", "won't read"},
		{200, "scan_config", "warning", "try again"},
		{200, "scan_client", "warning", "try again"},
		{200, "incomplete_page", "warning", "try again"},
		{200, "pagination", "warning", "try again"},
		{200, "invalid_object", "warning", "try again"},
		{200, "timeout", "warning", "try again"},
		{200, "page_limit", "warning", "try again"},
	} {
		t.Run(http.StatusText(tc.status)+"/"+tc.reason, func(t *testing.T) {
			t.Setenv("HOME", dir)
			if tc.status != http.StatusOK {
				t.Setenv("HOME", dir+"/cold")
			}
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				if tc.status == 403 && tc.reason == "" {
					return
				}
				fields := map[string]any{"bucket": bucket, "region": region, "job_key": strings.Repeat("a", 64),
					"access_key_id": "sentinel-A", "secret_access_key": "sentinel-S", "session_token": "sentinel-T",
					"read_prefixes": []string{"buildkit/org/17/3/"}, "write_prefix": "", "expiration": time.Now().Add(time.Hour)}
				if tc.reason != "" {
					fields["read_only_reason"] = tc.reason
				}
				switch tc.reason {
				case "repo_limit":
					fields["used_bytes_at_least"], fields["limit_bytes"] = (25<<30)+(3<<27), 25<<30
				case "workspace_limit":
					fields["limit_bytes"] = 50 << 30
				}
				_ = json.NewEncoder(w).Encode(fields)
			}))
			defer srv.Close()
			input := "XIT_CONTROL_PLANE=" + srv.URL + "\nXIT_SLOT=slot\nXIT_CACHE_TOKEN=sentinel-vend\n"
			var out bytes.Buffer
			if run(strings.NewReader(input), &out, &out, srv.Client().Transport, time.Now) != 0 {
				t.Fatal("build failed")
			}
			log := out.String()
			if strings.Count(log, "::") != 2 || !strings.Contains(log, "::"+tc.level+"::") || !strings.Contains(strings.ToLower(log), tc.want) || strings.Contains(log, "sentinel") {
				t.Errorf("expected a single safe %s about %s", tc.level, tc.want)
			}
			prefix := "XBuild didn't save this build's Docker layers."
			if tc.status != http.StatusOK {
				prefix = "This build won't read or save Docker layers."
			}
			if !strings.Contains(log, "::"+tc.level+"::"+prefix) {
				t.Error("wrong cache access description")
			}
			if strings.HasPrefix(tc.reason, "sentinel") && !strings.Contains(log, "::notice::"+prefix+"\n") {
				t.Error("unexpected advice or server text in the notice")
			}
			if tc.reason == "workspace_limit" && !strings.Contains(log, prefix+" The workspace's cache is full (limit 50 GiB).\n") {
				t.Error("workspace message must include only the limit")
			}
			if tc.reason == "repo_limit" && !strings.Contains(log, "at least 25.3 GiB used, limit 25 GiB") {
				t.Error("missing repository usage and limit")
			}
			if !regexp.MustCompile(`(?m)^imported=true cached_steps=0 solve_ms=[0-9]+\n$`).MatchString(log) {
				t.Error("expected import completion and zero cached steps")
			}
		})
	}
}
