package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

// The sandbox's code has no network, so what it can import has to be there
// already. This file puts it there, in two ways:
//
//   - images: the usual libraries and tools, built once from the Dockerfiles below
//   - install_packages: more packages, downloaded by a separate container that
//     sees neither the workspace nor any code from the chat, into a volume the
//     code containers mount read-only at /pkgs

// The last lines give the non-root user a name and let git work in /work.
const sandboxUserSetup = `RUN (id 1000 >/dev/null 2>&1 || useradd -u 1000 -M -d /tmp sandbox) \
 && git config --system --add safe.directory '*' \
 && git config --system user.name sandbox && git config --system user.email sandbox@localhost
`

var pythonDockerfile = `FROM python:3.12-slim
RUN apt-get update && apt-get install -y --no-install-recommends \
  build-essential git curl wget jq sqlite3 ripgrep zip unzip file procps less tree bc graphviz \
 && rm -rf /var/lib/apt/lists/*
RUN pip install --no-cache-dir --root-user-action=ignore \
  ` + pipLines(pythonPackages) + `
ENV MPLBACKEND=Agg MPLCONFIGDIR=/tmp/.mpl
` + sandboxUserSetup

// pythonPackages is what the python image adds, one line of the Dockerfile
// each. The model is told the same list.
var pythonPackages = [][]string{
	{"numpy", "pandas", "scipy", "matplotlib", "seaborn", "scikit-learn", "statsmodels", "sympy", "networkx", "pillow"},
	{"requests", "httpx", "beautifulsoup4", "lxml", "pyyaml", "openpyxl", "pypdf", "python-docx"},
	{"flask", "fastapi", "uvicorn", "pydantic", "sqlalchemy", "jinja2"},
	{"pytest", "pytest-cov", "pytest-mock", "pytest-asyncio", "hypothesis", "black", "ruff", "mypy"},
	{"rich", "click", "tqdm", "tabulate", "faker", "psutil"},
}

func pipLines(groups [][]string) string {
	lines := make([]string, len(groups))
	for i, g := range groups {
		lines[i] = strings.Join(g, " ")
	}
	return strings.Join(lines, " \\\n  ")
}

// pythonExtras lists the packages for the model.
var pythonExtras = func() string {
	var all []string
	for _, g := range pythonPackages {
		all = append(all, g...)
	}
	return strings.Join(all, ", ")
}()

// Node looks for packages in every parent folder's node_modules, so the link in
// / makes the installed ones visible everywhere, to import as well as require.
const nodeDockerfile = `FROM node:22-slim
RUN apt-get update && apt-get install -y --no-install-recommends git curl jq ripgrep procps ca-certificates \
 && rm -rf /var/lib/apt/lists/*
RUN npm install -g --no-audit --no-fund typescript tsx jest eslint prettier && rm -rf /root/.npm
RUN ln -s /pkgs/node/node_modules /node_modules
` + sandboxUserSetup

const gccDockerfile = `FROM gcc:15
RUN apt-get update && apt-get install -y --no-install-recommends cmake ninja-build gdb valgrind \
 && rm -rf /var/lib/apt/lists/*
` + sandboxUserSetup

const (
	sandboxStartLimit = 25 * time.Minute  // building or pulling an image the first time
	sandboxStartWait  = 150 * time.Second // how long one call waits for that
	sandboxVolume     = "guanaco-sandbox-packages"
)

// image returns the image to start a runtime from, building it when needed. If
// that fails the plain image still works; note then says what is missing.
func (s *sandbox) image(ctx context.Context, rt string, fresh bool) (image, note string) {
	plain, dockerfile := s.opts.images[rt], s.opts.builds[rt]
	if dockerfile == "" {
		return plain, ""
	}
	select { // one build at a time
	case s.building <- struct{}{}:
		defer func() { <-s.building }()
	case <-ctx.Done():
		return plain, ""
	}
	sum := sha256.Sum256([]byte(dockerfile)) // a changed recipe gets a new image
	image = fmt.Sprintf("guanaco-sandbox-%s:%x", rt, sum[:6])
	args := []string{"build", "-q", "-t", image}
	if s.opts.engine == "wslc" {
		args = []string{"build", "--progress", "quiet", "-t", image}
	}
	if fresh {
		args = append(args, "--pull")
	} else if r := s.engine(ctx, nil, "image", "inspect", image); r.err == nil && r.code == 0 {
		return image, ""
	}
	fmt.Fprintf(os.Stderr, "guanaco sandbox: building the %s image (a few minutes, once)...\n", rt)
	r := s.engine(ctx, strings.NewReader(dockerfile), append(args, "-")...)
	if r.err == nil && r.code == 0 {
		return image, ""
	}
	if ctx.Err() == nil {
		fmt.Fprintf(os.Stderr, "guanaco sandbox: building the %s image failed: %s %v\n", rt, strings.TrimSpace(r.stderr), r.err)
	}
	return plain, "Note: the extra " + rt + " packages and tools could not be set up, so this is the plain image. Restarting the sandbox tries again."
}

// ───────────────────────── install_packages ─────────────────────────

type sandboxInstall struct {
	cancel context.CancelFunc
	done   chan struct{}
	text   string
	err    error
}

// Names and versions from the package index only: no options, paths or URLs.
var (
	rePyPkg  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*(\[[A-Za-z0-9,._-]+\])?([<>=!~]=?[A-Za-z0-9.*,<>=!~+_-]+)?$`)
	reNpmPkg = regexp.MustCompile(`^(@[a-z0-9][a-z0-9._~-]*/)?[A-Za-z0-9][A-Za-z0-9._~-]*(@[A-Za-z0-9.^~<>=*_+-]+)?$`)
)

// installPy runs pip in isolated mode (-I) without the folder of installed
// packages on sys.path, so nothing in it can run in this container, the only
// one with a network, not even as an optional import. The price: pip doesn't
// see what is installed, and may download a dependency again.
const installPy = `import runpy, sys
sys.argv = ["pip", "install", "--user", "--only-binary=:all:", "--no-input", "--keyring-provider=disabled", "--no-cache-dir",
            "--disable-pip-version-check", "--root-user-action=ignore", "--no-warn-script-location", "--progress-bar=off", "--", *sys.argv[1:]]
runpy.run_module("pip", run_name="__main__", alter_sys=True)
`

// Only ready-made packages: wheels, and npm packages without their install
// scripts, so installing runs none of their code. Files are unpacked by root;
// chmod lets the non-root code containers read them.
var installScripts = map[string]string{
	"python": `export PYTHONUSERBASE=/inst/python; mkdir -p "$PYTHONUSERBASE"
python3 -I -c "$PY" "$@"; c=$?
cd /inst/python && for d in lib/python3*/site-packages; do [ -d "$d" ] && ln -sfn "$d" site; done
chmod -R a+rX /inst/python 2>/dev/null || true
exit $c`,
	"node": `mkdir -p /inst/node; cd /inst/node
npm install --prefix /inst/node --ignore-scripts --no-audit --no-fund --no-update-notifier --cache /inst/.tmp/npm -- "$@"; c=$?
chmod -R a+rX /inst/node 2>/dev/null || true
exit $c`,
}

func packageList(raw json.RawMessage) ([]string, error) {
	var list []string
	if json.Unmarshal(raw, &list) != nil {
		var one string // models also send "numpy pandas"
		if json.Unmarshal(raw, &one) != nil {
			return nil, errors.New("packages must be a list of package names")
		}
		list = []string{one}
	}
	var out []string
	for _, p := range list {
		for _, f := range strings.Fields(p) {
			if f = strings.Trim(f, ","); f != "" {
				out = append(out, f)
			}
		}
	}
	if len(out) == 0 || len(out) > 20 {
		return nil, errors.New("give between 1 and 20 package names")
	}
	return out, nil
}

// install downloads packages into the volume. It outlives a call that gives up
// waiting; the same call again then picks up the result.
func (s *sandbox) install(ctx context.Context, lang string, raw json.RawMessage) (string, error) {
	if s.opts.volume == "" {
		return "", errors.New("installing packages is turned off")
	}
	rt := runtimeName(lang)
	re := map[string]*regexp.Regexp{"python": rePyPkg, "node": reNpmPkg}[rt]
	if re == nil {
		return "", errors.New("packages can be installed for python or node")
	}
	pkgs, err := packageList(raw)
	if err != nil {
		return "", err
	}
	for _, p := range pkgs {
		if len(p) > 100 || !re.MatchString(p) {
			return "", fmt.Errorf("%q is not a package name (use the name, optionally with a version; no URLs, paths or options)", truncateRunes(p, 100))
		}
	}
	sorted := slices.Clone(pkgs)
	slices.Sort(sorted)
	key := rt + " " + strings.Join(slices.Compact(sorted), " ") // the same packages in any order
	s.mu.Lock()
	in := s.installs[key]
	if in == nil {
		if s.closed {
			s.mu.Unlock()
			return "", errors.New("the sandbox is shutting down")
		}
		s.seq++
		ictx, cancel := context.WithTimeout(context.Background(), sandboxStartLimit)
		in = &sandboxInstall{cancel: cancel, done: make(chan struct{})}
		s.installs[key] = in
		go s.runInstall(ictx, in, rt, fmt.Sprintf("guanaco-sbx-install-%d-%s", s.seq, s.tag), pkgs)
		go func() { // a result nobody came back for is forgotten after a while
			<-in.done
			time.Sleep(10 * time.Minute)
			s.mu.Lock()
			if s.installs[key] == in {
				delete(s.installs, key)
			}
			s.mu.Unlock()
		}()
	}
	s.mu.Unlock()
	wait := time.NewTimer(sandboxStartWait)
	defer wait.Stop()
	select {
	case <-in.done:
	case <-wait.C:
		return "Still installing. Call install_packages again with the same packages in a minute to get the result.", nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
	s.mu.Lock()
	if s.installs[key] == in {
		delete(s.installs, key)
	}
	s.mu.Unlock()
	return in.text, in.err
}

func (s *sandbox) runInstall(ctx context.Context, in *sandboxInstall, rt, name string, pkgs []string) {
	defer close(in.done)
	defer in.cancel()
	if in.err = s.ensureEngine(ctx); in.err != nil {
		return
	}
	image, _ := s.image(ctx, rt, false)
	select { // one install at a time: they share a folder
	case s.installing <- struct{}{}:
		defer func() { <-s.installing }()
	case <-ctx.Done():
		in.err = errors.New("the install was stopped")
		return
	}
	args := []string{"run", "--rm", "--name", name, "--label", sandboxLabel,
		"--network", "bridge",
		"--memory", s.opts.memory, "--cpus", s.opts.cpus,
		"--tmpfs", "/tmp:rw,size=256m", "--cap-drop", "ALL",
		// Root without any capability: it owns the volume, which other users can only read.
		"--user", "0:0", "-e", "HOME=/tmp", "-e", "TMPDIR=/inst/.tmp", "-e", "PY=" + installPy,
		"--mount", "type=volume,source=" + s.opts.volume + ",target=/inst", "-w", "/tmp",
		"--entrypoint", "sh"}
	args = append(args, s.lockdown()...)
	script := `rm -rf /inst/.tmp; mkdir -p /inst/.tmp; trap 'rm -rf /inst/.tmp' EXIT` + "\n" + installScripts[rt]
	if s.opts.engine == "wslc" { // its stand-ins for the limits above
		args = append(append(args, wslcLimits(s.opts.memory, s.opts.pidsLimit)...), image, "-c", wslcNoNewPrivs, script)
	} else {
		args = append(args, image, "-c", script, "sh")
	}
	r := s.engine(ctx, nil, append(args, pkgs...)...)
	if ctx.Err() != nil {
		s.rm(name) // ending the CLI doesn't end the container
		in.err = errors.New("the install was stopped before it finished")
		return
	}
	tail := func(t string, n int) string { return strings.TrimSpace(cutUTF8Suffix(t, n)) }
	switch {
	case r.err != nil:
		in.err = fmt.Errorf("can't run %s: %v", s.opts.engine, r.err)
	case r.code != 0:
		in.err = fmt.Errorf("installing %s failed. Only ready-made packages can be installed (Python wheels; npm packages without install scripts).\n%s",
			strings.Join(pkgs, " "), tail(r.stderr+"\n"+r.stdout, 3000))
	default:
		in.text = "Installed for " + rt + ": " + strings.Join(pkgs, " ") + ". They stay installed and can be used right away.\n" + tail(r.stdout, 600)
	}
}
