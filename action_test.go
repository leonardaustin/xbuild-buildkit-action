package action

import (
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
	for name, body := range map[string]string{"uname": "echo test", "sudo": "exit 1", "docker": docker} {
		if err := os.WriteFile(dir+"/"+name, []byte("#!/bin/bash -e\n"+body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	// Keep the selected toolchain when the test replaces HOME.
	root, err := exec.Command("go", "env", "GOROOT").CombinedOutput()
	if err != nil {
		t.Fatalf("go env GOROOT: %v %s", err, root)
	}
	action := func() *exec.Cmd {
		cmd := exec.Command("bash", "run.sh")
		cmd.Env = append(os.Environ(),
			"PATH="+dir+":"+strings.TrimSpace(string(root))+"/bin:"+os.Getenv("PATH"), "RUNNER_TEMP="+dir, "HOME="+dir,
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
	if _, stat := os.Stat(dir + "/removed"); err != nil || stat != nil || !strings.Contains(string(out), "imported=false cached_steps=0 solve_ms=") {
		t.Fatalf("cold action or teardown failed: %v %v", err, stat)
	}
	for _, step := range []string{"version", "create", "inspect", "go"} {
		t.Run(step, func(t *testing.T) {
			cmd := action()
			if step == "go" {
				// run.sh prefers the toolcache Go, so break whichever Go it picks.
				cmd.Env = append(cmd.Env, "GOROOT="+dir+"/missing-goroot")
			} else {
				if err := os.WriteFile(dir+"/"+step, []byte("#!/bin/bash\nexit 1\n"), 0700); err != nil {
					t.Fatal(err)
				}
				defer func() { _ = os.Remove(dir + "/" + step) }()
			}
			out, err := cmd.CombinedOutput()
			if err != nil || strings.Count(string(out), "plain\n") != 1 {
				t.Fatalf("expected one plain docker build after %s failure: %v", step, err)
			}
			if (step == "version" || step == "go") && !strings.Contains(string(out), "::notice::XBuild cache skipped: ") {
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
