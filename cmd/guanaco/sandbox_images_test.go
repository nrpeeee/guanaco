package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestInstallRunsApartFromTheWorkspace(t *testing.T) {
	s, f := testSandbox(nil)
	s.opts.volume = "vol"
	out, err := s.call(context.Background(), "install_packages", json.RawMessage(`{"packages":["polars","duckdb==1.1.0"]}`))
	if err != nil || !strings.Contains(out, "Installed for python: polars duckdb==1.1.0") {
		t.Fatalf("%q, %v", out, err)
	}
	args := f.calls[0]
	all := strings.Join(args, " ")
	for _, want := range []string{"--network bridge", "--read-only", "--cap-drop ALL", "source=vol,target=/inst", "--only-binary=:all:", "py:test"} {
		if !strings.Contains(all, want) {
			t.Errorf("install lacks %q", want)
		}
	}
	if strings.Contains(all, "/work") || strings.Contains(all, s.opts.workspace) {
		t.Errorf("the container with a network must not see the workspace: %s", all)
	}
	if !slices.Equal(args[len(args)-2:], []string{"polars", "duckdb==1.1.0"}) {
		t.Errorf("packages: %v", args[len(args)-2:])
	}
	// The code containers get the volume read-only and still have no network.
	run := strings.Join(s.runArgs("n", "py:test"), " ")
	if !strings.Contains(run, "source=vol,target=/pkgs,readonly") || !strings.Contains(run, "--network none") {
		t.Errorf("run args: %s", run)
	}
}

func TestInstallTakesOnlyPackageNames(t *testing.T) {
	s, f := testSandbox(nil)
	s.opts.volume = "vol"
	for _, bad := range []string{
		`{"packages":[]}`, `{"packages":["--index-url=http://x"]}`, `{"packages":["-r","x"]}`, `{"packages":["git+https://x/y"]}`,
		`{"packages":["./local"]}`, `{"packages":["x @ http://h/x.whl"]}`, `{"packages":["a;rm"]}`, `{"packages":["$(id)"]}`,
		`{"packages":["user/repo"],"language":"node"}`, `{"packages":["a@http://x"],"language":"node"}`, `{"packages":["x"],"language":"rust"}`,
	} {
		if out, err := s.call(context.Background(), "install_packages", json.RawMessage(bad)); err == nil {
			t.Errorf("%s was accepted: %s", bad, out)
		}
	}
	if len(f.calls) != 0 {
		t.Errorf("bad names reached the engine: %v", f.calls)
	}
	for _, good := range []string{
		`{"packages":"numpy, pandas>=2,<3"}`, `{"packages":["uvicorn[standard]~=0.30"]}`,
		`{"packages":["@types/node@^22","lodash"],"language":"javascript"}`,
	} {
		if _, err := s.call(context.Background(), "install_packages", json.RawMessage(good)); err != nil {
			t.Errorf("%s: %v", good, err)
		}
	}
}

func TestImageIsBuiltOnceOrFallsBack(t *testing.T) {
	built, fail := false, false
	s, f := testSandbox(nil)
	f.reply = func(a []string) execResult {
		switch {
		case a[0] == "image" && !built:
			return execResult{code: 1}
		case a[0] == "build" && fail:
			return execResult{code: 1, stderr: "no network"}
		case a[0] == "build":
			built = true
		}
		return execResult{}
	}
	s.opts.builds = map[string]string{"python": "FROM x"}
	ctx := context.Background()
	img, note := s.image(ctx, "python", false)
	if !strings.HasPrefix(img, "guanaco-sandbox-python:") || note != "" || f.stdin[1] != "FROM x" {
		t.Fatalf("%q %q %q", img, note, f.stdin)
	}
	s.image(ctx, "python", false)
	if n := len(f.calls); n != 3 { // inspect, build, inspect
		t.Errorf("want no second build: %v", f.calls)
	}
	built, fail = false, true
	out, err := s.call(ctx, "run_command", json.RawMessage(`{"command":"x"}`))
	if err != nil || !strings.Contains(out, "could not be set up") {
		t.Errorf("the model must hear that packages are missing: %q, %v", out, err)
	}
	if last := f.calls[len(f.calls)-2]; last[0] != "run" || !slices.Contains(last, "py:test") {
		t.Errorf("want the plain image: %v", last)
	}
}

func TestRuntimeAliases(t *testing.T) {
	for in, want := range map[string]string{"": "python", "bash": "python", "Python3": "python", "nodejs": "node", "typescript": "node", "c++": "gcc", "gcc": "gcc", "golang": "go"} {
		if got := runtimeName(in); got != want {
			t.Errorf("%q: %s, want %s", in, got, want)
		}
	}
}

func TestVanishedContainerIsReplaced(t *testing.T) {
	execs := 0
	s, f := testSandbox(nil)
	f.reply = func(a []string) execResult {
		if a[0] == "exec" {
			if execs++; execs == 1 {
				return execResult{code: 1, stderr: "Error response from daemon: No such container: x"}
			}
			return execResult{stdout: "ok"}
		}
		return execResult{}
	}
	out, err := s.call(context.Background(), "run_command", json.RawMessage(`{"command":"cat","stdin":"in"}`))
	if err != nil || !strings.Contains(out, "ok") {
		t.Fatalf("%q, %v", out, err)
	}
	if f.stdin[len(f.stdin)-1] != "in" {
		t.Error("the second try lost its input")
	}
}

// These build the real images and install real packages
// (about 2 GB of downloads the first time).
func TestSandboxDockerPackages(t *testing.T) { testPackages(t, "docker") }
func TestSandboxWSLCPackages(t *testing.T) {
	if os.Getenv("GUANACO_SANDBOX_ALL") == "" { // wslc is always running, so this would always download
		t.Skip("set GUANACO_SANDBOX_ALL=1")
	}
	testPackages(t, "wslc")
}

func testPackages(t *testing.T, engine string) {
	cli := engineCLI(t, engine)
	s := newSandbox(sandboxOpts{engine: engine, cli: cli, workspace: t.TempDir(), memory: "2g", cpus: "2", volume: "guanaco-test-" + randID(),
		images: map[string]string{}, builds: map[string]string{}})
	for _, r := range sandboxRuntimes {
		s.opts.images[r.name], s.opts.builds[r.name] = r.image, r.build
	}
	defer exec.Command(cli, "volume", "rm", s.opts.volume).Run()
	defer s.removeAll()
	ctx := context.Background()
	for _, rt := range []string{"python", "node", "gcc"} {
		start := time.Now()
		pctx, cancel := context.WithTimeout(ctx, sandboxStartLimit)
		if _, err := s.ensure(pctx, rt); err != nil {
			t.Fatalf("%s: %v", rt, err)
		}
		cancel()
		if s.ctrs[rt].note != "" {
			t.Fatalf("building the %s image failed", rt)
		}
		t.Logf("%s ready after %v", rt, time.Since(start).Round(time.Second))
	}
	call := func(name string, args map[string]any, want string) {
		t.Helper()
		b, _ := json.Marshal(args)
		start := time.Now()
		out, err := s.call(ctx, name, b)
		if err != nil || !strings.Contains(out, want) {
			t.Errorf("%s %s\nwant %q, got: %s %v", name, b, want, out, err)
		}
		t.Logf("%s (%v): %.300s", name, time.Since(start).Round(time.Millisecond), out)
	}
	m := func(kv ...any) map[string]any {
		o := map[string]any{"timeout_seconds": 60}
		for i := 0; i < len(kv); i += 2 {
			o[kv[i].(string)] = kv[i+1]
		}
		return o
	}
	call("run_code", m("language", "python", "code", `
import numpy as np, pandas as pd, sklearn.linear_model as lm, matplotlib.pyplot as plt, scipy, sympy, requests, bs4, flask, fastapi, openpyxl
x = np.arange(100).reshape(-1, 1)
print("slope", round(lm.LinearRegression().fit(x, 3 * x).coef_[0][0], 3))
plt.plot(x); plt.savefig("/work/p.png"); pd.DataFrame({"a": [1]}).to_excel("/work/a.xlsx"); print("saved")`), "saved")
	call("run_command", m("command", `printf 'def test_a():\n    assert 1\n' > test_a.py; pytest -q 2>&1 | tail -1; git init -q r && cd r && echo a > a && git add . && git commit -qm x && git log --oneline | wc -l; jq -n 1+1`), "1 passed")
	call("run_code", m("language", "python", "code", "import polars"), "ModuleNotFoundError")
	call("install_packages", m("packages", []string{"polars", "cowsay"}), "Installed")
	call("run_code", m("language", "python", "code", "import polars as p, numpy; print('rows', p.DataFrame({'a':[1,2]}).height, numpy.__file__)"), "rows 2 /usr/local")
	call("run_command", m("command", "cowsay -t hello"), "hello")
	call("install_packages", m("packages", []string{"numpy==2.1.0"}), "Installed") // another version than the image's
	call("run_code", m("language", "python", "code", "import numpy; print(numpy.__version__)"), "2.1.0")
	call("install_packages", m("packages", []string{"left-pad", "zod"}, "language", "node"), "Installed")
	call("install_packages", m("packages", "nanoid", "language", "js"), "Installed")
	call("run_code", m("language", "javascript", "code", "const l=require('left-pad'); const {z}=require('zod'); console.log(l('7',3,'0'), z.number().parse(5))"), "007 5")
	call("run_code", m("language", "typescript", "code", "import { nanoid } from 'nanoid'; const n: number = nanoid().length; console.log('id', n)"), "id 21")
	call("run_command", m("runtime", "javascript", "command", "tsc --version && jest --version"), "Version")
	call("run_command", m("runtime", "c++", "command", "cmake --version | head -1 && ninja --version"), "cmake")
	// Still locked down.
	call("run_command", m("command", "touch /pkgs/x 2>&1; curl -sm 3 https://pypi.org || echo offline"), "offline")
	call("run_command", m("command", "touch /pkgs/python/x || echo refused"), "refused")
	if _, err := s.call(ctx, "install_packages", json.RawMessage(`{"packages":["no-such-package-guanaco-x"]}`)); err == nil || !strings.Contains(err.Error(), "No matching distribution") {
		t.Errorf("unknown package: %v", err)
	}
}
