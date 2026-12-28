package action

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestPrivateBuilderHistory(t *testing.T) {
	b, err := os.ReadFile("run.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, guard := range []string{`[history]\n  maxEntries = 0`, `--buildkitd-config "$WORK/buildkitd.toml"`, `--driver-opt env.AWS_EC2_METADATA_DISABLED=true`, `history ls --builder "$BUILDER"`, `[[ -z $history_refs ]]`} {
		if !strings.Contains(string(b), guard) {
			t.Errorf("missing %s", guard)
		}
	}
}

func TestColdBuildAction(t *testing.T) {
	dir := t.TempDir()
	const docker = `test "$DOCKER_CONFIG" = "$HOME/auth"
test "$DOCKER_HOST|$DOCKER_CONTEXT|$DOCKER_TLS_VERIFY|$DOCKER_CERT_PATH" = 'unix:///test.sock|test|1|/cert path'
if env | grep -q '^AWS_'; then exit 1; fi
check_build_args() {
  touch "$HOME/solve"
  local expected=(-t test:ci --platform linux/amd64 --build-arg XIT_BUILD_SHA=abc
    --build-arg GO_VERSION=1.26.12 --build-arg 'MESSAGE=two words=ok'
    --label org.opencontainers.image.revision=abc --label 'example.com/image_name=two words=ok'
    -- /workspace/ctx)
  test "$#" -eq "${#expected[@]}"
  for arg in "${expected[@]}"; do
    test "$1" = "$arg"
    shift
  done
}
if [[ $1 == build ]]; then
  shift
  check_build_args "$@"
  echo plain
  exit 0
fi
if test -f "$HOME/$2"; then exit 1; fi
case "$2" in
  version) echo 'buildx v0.38.0 test';;
  create) grep -q 'maxEntries = 0' "$WORK/buildkitd.toml";;
  inspect) printf 'Name: %s\nDriver: docker-container\n' "$3";;
  build) test "$5" = --load; test "$6" = --progress=plain
    shift 6
    check_build_args "$@"
    sleep .01;;
  history) touch "$HOME/checked";;
  rm) test ! -f "$HOME/inspect"; test -f "$HOME/checked" && touch "$HOME/removed";;
  *) exit 1;;
esac`
	write := func(t *testing.T, name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(name, data, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range map[string]string{
		"uname": "if [[ $1 == -s ]]; then echo ${TEST_OS:-Linux}; else echo ${TEST_ARCH:-x86_64}; fi",
		"sudo":  "exit 1", "docker": docker,
		"go": "touch \"$HOME/go-called\"; exit 1",
	} {
		write(t, dir+"/"+name, []byte("#!/bin/bash -e\n"+body))
	}
	script, err := os.ReadFile("run.sh")
	if err != nil {
		t.Fatal(err)
	}
	write(t, dir+"/run.sh", script)
	// Use a native fixture so the real helper also runs on macOS.
	const helper = "s3cache-linux-amd64"
	if out, err := exec.Command("go", "build", "-o", dir+"/bin/"+helper, "./cmd/s3cache").CombinedOutput(); err != nil {
		t.Fatalf("building test fixture: %v %s", err, out)
	}
	binary, err := os.ReadFile(dir + "/bin/" + helper)
	if err != nil {
		t.Fatal(err)
	}
	line := fmt.Sprintf("%x  %s\n", sha256.Sum256(binary), helper)
	write(t, dir+"/bin/SHA256SUMS", []byte(line))
	action := func() *exec.Cmd {
		cmd := exec.Command("bash", "run.sh")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"PATH="+dir+":"+os.Getenv("PATH"), "RUNNER_TEMP="+dir, "HOME="+dir,
			"DOCKER_CONFIG="+dir+"/auth", "GITHUB_WORKSPACE=/workspace", "CTX=ctx", "IMAGE_TAG=test:ci", "KIT=test",
			"DOCKER_HOST=unix:///test.sock", "DOCKER_CONTEXT=test", "DOCKER_TLS_VERIFY=1", "DOCKER_CERT_PATH=/cert path",
			"GOOS=invalid", "GOARCH=invalid", "GOTOOLCHAIN=invalid",
			"GITHUB_REPOSITORY_ID=17", "GITHUB_RUN_ID=42", "GITHUB_RUN_ATTEMPT=1", "AWS_ACCESS_KEY_ID=ambient",
			"BUILD_PLATFORM=linux/amd64", "BUILD_ARGS=XIT_BUILD_SHA=abc\nGO_VERSION=1.26.12\nMESSAGE=two words=ok\n",
			"BUILD_LABELS=org.opencontainers.image.revision=abc\r\nexample.com/image_name=two words=ok\r\n")
		return cmd
	}
	cmd := action()
	out, err := cmd.CombinedOutput()
	if _, stat := os.Stat(dir + "/removed"); err != nil || stat != nil || !strings.Contains(string(out), "imported=false cached_steps=0 solve_ms=") || !strings.Contains(string(out), " manifest_import_completed=false") {
		t.Fatalf("cold action or teardown failed: %v %v", err, stat)
	}
	if _, err := os.Stat(dir + "/go-called"); !os.IsNotExist(err) {
		t.Fatalf("action invoked go or marker check failed: %v", err)
	}
	tampered := []byte("#!/bin/bash\ntouch \"$HOME/executed\"\n")
	for _, tc := range []struct {
		name, env, sums, reason string
		data                    []byte
	}{
		{"tampered", "TEST_ARCH=x86_64", line, "SHA-256 mismatch", tampered},
		{"missing", "TEST_ARCH=x86_64", line, "missing", nil},
		{"missing-line", "TEST_ARCH=x86_64", strings.Replace(line, helper, helper+".other", 1), "expected exactly one", binary},
		{"duplicate-line", "TEST_ARCH=x86_64", line + line, "expected exactly one", binary},
		{"unknown-arch", "TEST_ARCH=unknown", line, "unsupported", binary},
		{"non-linux", "TEST_OS=Darwin", line, "unsupported runner OS", binary},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.Mkdir(root+"/bin", 0700); err != nil {
				t.Fatal(err)
			}
			write(t, root+"/run.sh", script)
			write(t, root+"/bin/SHA256SUMS", []byte(tc.sums))
			if tc.data != nil {
				write(t, root+"/bin/"+helper, tc.data)
			}
			cmd := action()
			cmd.Dir = root
			cmd.Env = append(cmd.Env, tc.env)
			out, err := cmd.CombinedOutput()
			if _, stat := os.Stat(dir + "/executed"); !os.IsNotExist(stat) {
				t.Fatalf("unchecked helper ran or marker check failed: %v", stat)
			}
			const notice = "::notice::XBuild cache skipped: "
			if err != nil || strings.Count(string(out), "plain\n") != 1 ||
				strings.Count(string(out), notice) != 1 || !strings.Contains(string(out), notice+tc.reason) {
				t.Fatalf("expected one notice and one plain build: %v\n%s", err, out)
			}
		})
	}
	for _, step := range []string{"version", "create", "inspect"} {
		t.Run(step, func(t *testing.T) {
			cmd := action()
			write(t, dir+"/"+step, nil)
			defer func() { _ = os.Remove(dir + "/" + step) }()
			out, err := cmd.CombinedOutput()
			if err != nil || strings.Count(string(out), "plain\n") != 1 {
				t.Fatalf("expected one plain docker build after %s failure: %v", step, err)
			}
			if step == "version" && !strings.Contains(string(out), "::notice::XBuild cache skipped: ") {
				t.Error("missing notice")
			}
		})
	}
	for _, path := range []string{"buildx", "plain"} {
		t.Run(path+"/malformed", func(t *testing.T) {
			if path == "plain" {
				if err := os.WriteFile(dir+"/version", nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			for _, input := range []struct{ env, diagnostic string }{
				{"IMAGE_TAG=", "invalid tag"},
				{"IMAGE_TAG=--push", "invalid tag"},
				{"BUILD_PLATFORM=--push", "invalid platform"},
				{"BUILD_ARGS=GO_VERSION=1.26.12\n--push=false", "build-args line 2 must be KEY=VALUE"},
				{"BUILD_ARGS=VALID=ok\nBAD-KEY=value", "build-args line 2 must be KEY=VALUE"},
				{"BUILD_ARGS=VALID=ok\nMISSING_EQUALS", "build-args line 2 must be KEY=VALUE"},
				{"BUILD_LABELS=valid=ok\nmissing", "labels line 2 must be KEY=VALUE"},
				{"BUILD_LABELS=valid=ok\n--push=false", "labels line 2 must be KEY=VALUE"},
				{"BUILD_LABELS=valid=ok\ninvalid key=value", "labels line 2 must be KEY=VALUE"},
			} {
				if err := os.Remove(dir + "/solve"); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				cmd := action()
				cmd.Env = append(cmd.Env, input.env)
				out, err := cmd.CombinedOutput()
				if err == nil || !strings.Contains(string(out), input.diagnostic) {
					t.Fatalf("expected rejection of %q: %v\n%s", input.env, err, out)
				}
				if _, err := os.Stat(dir + "/solve"); !os.IsNotExist(err) {
					t.Fatalf("malformed input %q reached a solve or marker could not be checked: %v", input.env, err)
				}
			}
		})
	}
}
