package releaseguard

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type workflowFile struct {
	Env  map[string]string      `yaml:"env"`
	Jobs map[string]workflowJob `yaml:"jobs"`
}

type workflowJob struct {
	Name   string            `yaml:"name"`
	Env    map[string]string `yaml:"env"`
	RunsOn string            `yaml:"runs-on"`
	Needs  any               `yaml:"needs"`
	Steps  []workflowStep    `yaml:"steps"`
}

type workflowStep struct {
	If    string            `yaml:"if"`
	Name  string            `yaml:"name"`
	Uses  string            `yaml:"uses"`
	Run   string            `yaml:"run"`
	Shell string            `yaml:"shell"`
	With  map[string]string `yaml:"with"`
	Env   map[string]string `yaml:"env"`
}

func TestCIReleaseCheckJob(t *testing.T) {
	workflow := loadWorkflow(t, ".github/workflows/ci.yml")
	requirePublicModuleWorkflow(t, workflow)
	job := requireJob(t, workflow, "release-check")
	if job.RunsOn != "ubuntu-latest" {
		t.Fatalf("release-check runs-on = %q, want ubuntu-latest", job.RunsOn)
	}
	requireStep(t, job, func(step workflowStep) bool {
		return step.Uses == "actions/checkout@v7" && step.With["fetch-depth"] == "0"
	}, "checkout with fetch-depth 0")
	requireStep(t, job, func(step workflowStep) bool {
		return step.Uses == "actions/setup-go@v7" && step.With["go-version"] == "1.27.5"
	}, "setup-go 1.27.5")
	requireGoReleaserStep(t, job, "check")
	requireGoReleaserStep(t, job, "release --snapshot --clean --skip=publish")
	requireRun(t, job, "Check release artifacts", "scripts/check-release-artifacts.sh --manifest-only dist")
	requireStep(t, job, func(step workflowStep) bool {
		return step.Uses == "actions/upload-artifact@v7" &&
			step.With["name"] == "ratchet-snapshot-dist" &&
			step.With["path"] == "dist"
	}, "upload ratchet-snapshot-dist artifact")
}

func TestCIUsesCompatibleLinterAndCaskHook(t *testing.T) {
	workflow := loadWorkflow(t, ".github/workflows/ci.yml")
	requireStep(t, requireJob(t, workflow, "lint"), func(step workflowStep) bool {
		return step.Uses == "golangci/golangci-lint-action@v9" &&
			step.With["version"] == "v2.16.0"
	}, "Go 1.27 compatible golangci-lint")
	cfg, err := LoadGoReleaserConfig(filepath.Join(repoRoot(t), ".goreleaser.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateHomebrewCaskConfig(cfg); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), ".goreleaser.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var cask struct {
		Homebrew []struct {
			Hooks struct {
				Post map[string]string `yaml:"post"`
			} `yaml:"hooks"`
		} `yaml:"homebrew_casks"`
	}
	if err := yaml.Unmarshal(raw, &cask); err != nil {
		t.Fatal(err)
	}
	const want = "on_macos do\n  run \"/usr/bin/codesign\", args: [\"--force\", \"--sign\", \"-\", \"{{ .StagedPath }}/ratchet\"]\nend\n"
	if len(cask.Homebrew) != 1 || len(cask.Homebrew[0].Hooks.Post) != 1 || cask.Homebrew[0].Hooks.Post["install_steps"] != want {
		t.Fatal("Homebrew cask must retain the macOS signing hook using the supported install_steps syntax")
	}
}

func TestWorkflowActionRuntimeMajors(t *testing.T) {
	common := []string{
		"actions/checkout@v7",
		"actions/setup-go@v7",
	}
	forbidden := []string{
		"actions/checkout@v4",
		"actions/setup-go@v5",
		"actions/upload-artifact@v4",
		"actions/github-script@v7",
		"codecov/codecov-action",
		"golangci/golangci-lint-action@v8",
		"require('@actions/github')",
	}
	tests := []struct {
		name     string
		path     string
		required []string
	}{
		{
			name: "CI",
			path: ".github/workflows/ci.yml",
			required: []string{
				"golangci/golangci-lint-action@v9",
			},
		},
		{
			name: "release",
			path: ".github/workflows/release.yml",
			required: []string{
				"actions/github-script@v9",
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			raw := loadWorkflowRaw(t, test.path)
			workflow := parseWorkflow(t, raw)
			required := append([]string{}, common...)
			required = append(required, test.required...)
			for _, action := range required {
				name, version, ok := strings.Cut(action, "@")
				if !ok {
					t.Fatalf("invalid required action %q", action)
				}
				requireWorkflowActionVersion(t, workflow, name, version)
			}
			for _, legacy := range forbidden {
				if strings.Contains(raw, legacy) {
					t.Errorf("%s contains forbidden legacy runtime %q", test.path, legacy)
				}
			}
		})
	}
}

func TestCIPreservesRaceCoverageWithoutExternalUploader(t *testing.T) {
	workflow := loadWorkflow(t, ".github/workflows/ci.yml")
	for id, name := range map[string]string{
		"test":                 "Test",
		"tui-smoke":            "TUI Smoke",
		"windows-conpty-smoke": "Windows ConPTY Smoke",
		"windows-build":        "Windows Build",
	} {
		if got := requireJob(t, workflow, id).Name; got != name {
			t.Errorf("required job %s name = %q, want %q", id, got, name)
		}
	}
	job := requireJob(t, workflow, "test")
	const race = "go test -race -coverprofile=coverage.out -covermode=atomic -skip '^(TestACPClientExecBinarySmoke|TestACPClientLifecycleBinarySmoke)' ./..."
	const check = "test -s coverage.out\ntest \"$(head -n 1 coverage.out)\" = 'mode: atomic'\ntest \"$(wc -l < coverage.out)\" -gt 1\ngo tool cover -func=coverage.out >/dev/null\n"
	const upload = "actions/upload-artifact@043fb46d1a93c77aae656e7c1c64a875d1fc6a0a"
	requireStep(t, job, func(step workflowStep) bool {
		return step.Name == "Test with race detector" && step.Run == race && step.If == ""
	}, "unchanged race coverage command")
	requireStep(t, job, func(step workflowStep) bool {
		return step.Name == "Require race coverage profile" && step.Run == check && step.If == ""
	}, "nonempty atomic coverage with valid records")
	requireStep(t, job, func(step workflowStep) bool {
		return step.Name == "Upload race coverage artifact" && step.Uses == upload && step.If == "" &&
			step.With["name"] == "ratchet-race-coverage" && step.With["path"] == "coverage.out" &&
			step.With["if-no-files-found"] == "error"
	}, "pinned first-party coverage artifact")
	raw := loadWorkflowRaw(t, ".github/workflows/ci.yml")
	requireTextOrder(t, raw, "Test with race detector", "Require race coverage profile")
	requireTextOrder(t, raw, "Require race coverage profile", "Upload race coverage artifact")
}

func TestCIWindowsBuildUsesRunnerTemp(t *testing.T) {
	raw := loadWorkflowRaw(t, ".github/workflows/ci.yml")
	if strings.Contains(raw, "/tmp/ratchet-windows-") {
		t.Fatalf("ci workflow must not write fixed /tmp ratchet windows outputs")
	}
	workflow := parseWorkflow(t, raw)
	job := requireJob(t, workflow, "windows-build")
	requireRun(t, job, "Build Windows binaries", "$RUNNER_TEMP")
	requireRun(t, job, "Build Windows binaries", "GOOS=windows GOARCH=amd64")
	requireRun(t, job, "Build Windows binaries", "GOOS=windows GOARCH=arm64")

	smoke := requireJob(t, workflow, "windows-release-smoke")
	if smoke.RunsOn != "windows-2025" {
		t.Fatalf("windows-release-smoke runs-on = %q, want windows-2025", smoke.RunsOn)
	}
	requireRun(t, smoke, "Build and run Windows command binary", "$env:RUNNER_TEMP")
	requireRun(t, smoke, "Build and run Windows command binary", "ratchet.exe")
	requireRun(t, smoke, "Build and run Windows command binary", "go build -o $exe ./cmd/ratchet")
	requireRun(t, smoke, "Build and run Windows command binary", "& $exe --version")
	requireRun(t, smoke, "Build and run Windows command binary", "& $exe help")
}

func TestCITUISmokeAndTapPreflightJobs(t *testing.T) {
	workflow := loadWorkflow(t, ".github/workflows/ci.yml")

	smoke := requireJob(t, workflow, "tui-smoke")
	requireRun(t, smoke, "Run untagged smoke tests", "go test ./cmd/ratchet ./internal/tui -run 'HarnessSmoke|TUIBinarySmoke|StartupSmoke' -count=1 -timeout=10m")
	requireRun(t, smoke, "Run tagged client smoke tests", "go test -tags tui_smoke ./internal/client -run 'ConnectSmokeUnix' -count=1")
	requireRun(t, smoke, "Run tagged daemon smoke tests", "go test -tags tui_smoke ./internal/daemon -run 'SmokeService|ListJobs' -count=1")

	windowsSmoke := requireJob(t, workflow, "windows-conpty-smoke")
	if windowsSmoke.RunsOn != "windows-2025" {
		t.Fatalf("windows-conpty-smoke runs-on = %q, want windows-2025", windowsSmoke.RunsOn)
	}
	requireRun(t, windowsSmoke, "Run Windows ConPTY smoke tests", "go test -tags tui_smoke ./internal/client ./internal/daemon ./internal/tui")
	requireRun(t, windowsSmoke, "Run Windows ConPTY smoke tests", "WindowsConPTY")

	tap := requireJob(t, workflow, "tap-preflight")
	if tap.Env["GH_TOKEN"] != "${{ secrets.GITHUB_TOKEN }}" {
		t.Fatal("tap preflight lost its scoped read credential")
	}
	requireRun(t, tap, "Clone Homebrew tap", "gh repo clone GoCodeAlone/homebrew-tap")
	requireRun(t, tap, "Run tap preflight", "RATCHET_RELEASE_GUARD_MODE=tap-preflight")
	requireRun(t, tap, "Run tap preflight", "RATCHET_RELEASE_GUARD_TAP=")
	requireRun(t, tap, "Run tap preflight", "go test -count=1 ./internal/releaseguard -run TestTapPreflight")
}

func TestCIRequiresWindowsProviderDurability(t *testing.T) {
	workflow := loadWorkflow(t, ".github/workflows/ci.yml")
	linuxSmoke := requireJob(t, workflow, "tui-smoke")
	requireStep(t, linuxSmoke, func(step workflowStep) bool {
		return step.Uses == "actions/checkout@v7" && step.With["fetch-depth"] == "0"
	}, "TUI smoke checkout with fetch-depth 0")
	requireRun(t, linuxSmoke, "Run production provider durability smoke",
		"go test ./cmd/ratchet -run 'HarnessSmokeDurableProviderSaveRestart' -count=1 -timeout=12m")
	var downgrade workflowStep
	requireStep(t, linuxSmoke, func(step workflowStep) bool {
		if step.Name != "Run production provider downgrade smoke" {
			return false
		}
		downgrade = step
		return true
	}, "production provider downgrade smoke")
	if downgrade.Shell != "bash" {
		t.Fatalf("downgrade smoke shell = %q, want bash", downgrade.Shell)
	}
	if got := downgrade.Env["RATCHET_DOWNGRADE_BASE_SHA"]; got != "8cb5602166ffe529a0f05101dff583bad0919415" {
		t.Fatalf("downgrade base SHA = %q", got)
	}
	for _, required := range []string{
		`log=$(mktemp)`,
		`trap 'rm -f "$log"' EXIT`,
		`if ! go test -json ./cmd/ratchet -run '^TestHarnessSmokeDurableProviderDowngrade$' -count=1 -timeout=12m >"$log"; then`,
		`select(.Action == "fail" or .Action == "skip") | {Action,Package,Elapsed}`,
		`select(.Action == "pass" and .Test == "TestHarnessSmokeDurableProviderDowngrade")`,
	} {
		if !strings.Contains(downgrade.Run, required) {
			t.Fatalf("downgrade smoke missing %q", required)
		}
	}
	for _, forbidden := range []string{
		"github.event.before",
		"github.event.pull_request.base.sha",
		`cat "$log"`,
		".Output",
	} {
		if strings.Contains(downgrade.Run, forbidden) || strings.Contains(downgrade.Env["RATCHET_DOWNGRADE_BASE_SHA"], forbidden) {
			t.Fatalf("downgrade smoke contains forbidden moving/raw evidence %q", forbidden)
		}
	}

	windowsSmoke := requireJob(t, workflow, "windows-conpty-smoke")
	requireRun(t, windowsSmoke, "Run Windows daemon lock tests",
		"go test ./internal/daemon -run 'DaemonLock' -count=1")
	requireRun(t, windowsSmoke, "Run Windows ConPTY provider save",
		"go test -tags tui_smoke ./internal/tui -run 'WindowsConPTYProviderSave' -count=1 -timeout=10m")
}

func TestCIRequiresNativeWindowsBackgroundPersistence(t *testing.T) {
	workflow := loadWorkflow(t, ".github/workflows/ci.yml")
	job := requireJob(t, workflow, "windows-conpty-smoke")
	if job.RunsOn != "windows-2025" {
		t.Fatalf("windows-conpty-smoke runs-on = %q, want windows-2025", job.RunsOn)
	}
	requireRun(t, job, "Run Windows ACP background persistence tests",
		"go test ./internal/acpclient -run '^TestBackgroundWindows' -count=1")
}

func TestCIIsolatesACPClientLifecycleBinarySmoke(t *testing.T) {
	workflow := loadWorkflow(t, ".github/workflows/ci.yml")
	const command = "go test ./internal/acpclient -run '^TestACPClientLifecycleBinarySmoke' -count=1 -timeout=5m"

	linux := requireJob(t, workflow, "test")
	requireRun(t, linux, "Run ACP client lifecycle smoke", command)
	requireRun(t, linux, "Test with race detector",
		"-skip '^(TestACPClientExecBinarySmoke|TestACPClientLifecycleBinarySmoke)'")

	windows := requireJob(t, workflow, "windows-conpty-smoke")
	requireRun(t, windows, "Run ACP client lifecycle smoke", command)
}

func TestReleaseWorkflowPrePublishGuards(t *testing.T) {
	workflow := loadWorkflow(t, ".github/workflows/release.yml")
	job := requireJob(t, workflow, "release")
	requirePublicModuleWorkflow(t, workflow)
	if job.Env["GH_TOKEN"] != "${{ secrets.RELEASES_TOKEN || github.token }}" {
		t.Fatal("release lost its scoped read credential")
	}
	requireGoReleaserStep(t, job, "check")
	requireGoReleaserStep(t, job, "release --snapshot --clean --skip=publish")
	requireRun(t, job, "Check snapshot release artifacts", "scripts/check-release-artifacts.sh --manifest-only dist")
	requireRun(t, job, "Check draft release config", "go test -count=1 ./internal/releaseguard -run TestGoReleaserReleaseDraftConfig")
	requireRun(t, job, "Run tap preflight", "RATCHET_RELEASE_GUARD_MODE=tap-preflight")
	requireRun(t, job, "Run tap preflight", "go test -count=1 ./internal/releaseguard -run TestTapPreflight")
	requireStep(t, job, func(step workflowStep) bool {
		return step.Name == "Publish GitHub draft with GoReleaser" &&
			step.Uses == "goreleaser/goreleaser-action@v7" &&
			step.With["version"] == "v2.20.7" &&
			step.With["args"] == "release --clean" &&
			step.Env["GITHUB_TOKEN"] == "${{ secrets.GITHUB_TOKEN }}" &&
			step.Env["HOMEBREW_TAP_TOKEN"] == ""
	}, "GoReleaser draft publish without HOMEBREW_TAP_TOKEN")

	raw := loadWorkflowRaw(t, ".github/workflows/release.yml")
	requireTextOrder(t, raw, "args: check", "args: release --snapshot --clean --skip=publish")
	requireTextOrder(t, raw, "args: release --snapshot --clean --skip=publish", "Check snapshot release artifacts")
	requireTextOrder(t, raw, "Check draft release config", "Publish GitHub draft with GoReleaser")
	requireTextOrder(t, raw, "Run tap preflight", "Publish GitHub draft with GoReleaser")
}

func TestReleaseWorkflowPostPublishGuards(t *testing.T) {
	raw := loadWorkflowRaw(t, ".github/workflows/release.yml")
	workflow := parseWorkflow(t, raw)
	job := requireJob(t, workflow, "release")

	requireRun(t, job, "Resolve draft release", "draft")
	requireRun(t, job, "Download draft release assets", "metadata.json")
	requireRun(t, job, "Check draft release assets", "RATCHET_RELEASE_GUARD_MODE=draft-assets")
	requireRun(t, job, "Check draft release assets", "RATCHET_RELEASE_GUARD_ASSETS=\"$RUNNER_TEMP/release-assets\"")
	requireRun(t, job, "Check draft release assets", "go test -count=1 ./internal/releaseguard -run TestDraftAssets")
	requireRun(t, job, "Render compatibility Homebrew formula", "scripts/render-homebrew-formula.sh dist dist/homebrew/Formula/ratchet-cli.rb")
	requireRun(t, job, "Clone Homebrew tap", "HOMEBREW_TAP_TOKEN")
	requireRun(t, job, "Publish generated Homebrew tap files", `scripts/publish-homebrew-cask.sh --push dist/homebrew/Casks/ratchet-cli.rb dist/homebrew/Formula/ratchet-cli.rb "$RUNNER_TEMP/homebrew-tap"`)
	requireRun(t, job, "Check tap post-publish state", "RATCHET_RELEASE_GUARD_MODE=tap-postcheck")
	requireRun(t, job, "Check tap post-publish state", "RATCHET_RELEASE_GUARD_TAP_NAMES=ratchet-cli")
	requireRun(t, job, "Check tap post-publish state", "RATCHET_RELEASE_GUARD_TAP_COMMITS=")
	requireRun(t, job, "Check tap post-publish state", "go test -count=1 ./internal/releaseguard -run TestTapPostcheck")
	requireRun(t, job, "Publish GitHub release", "updateRelease")

	requireTextOrder(t, raw, "Publish GitHub draft with GoReleaser", "Check draft release assets")
	requireTextOrder(t, raw, "Check draft release assets", "Render compatibility Homebrew formula")
	requireTextOrder(t, raw, "Render compatibility Homebrew formula", "Publish generated Homebrew tap files")
	requireTextOrder(t, raw, "Publish generated Homebrew tap files", "Check tap post-publish state")
	requireTextOrder(t, raw, "Check tap post-publish state", "Publish GitHub release")
}

func TestWorkflowsAvoidStaleWindowsRunnerAndReleaseExeExecution(t *testing.T) {
	for _, rel := range []string{".github/workflows/ci.yml", ".github/workflows/release.yml"} {
		raw := loadWorkflowRaw(t, rel)
		if strings.Contains(raw, "windows-latest") {
			t.Fatalf("%s must pin concrete Windows images instead of windows-latest", rel)
		}
	}
	raw := loadWorkflowRaw(t, ".github/workflows/release.yml")
	if strings.Contains(raw, "windows-2025") {
		t.Fatalf("release workflow must not add a Windows runner")
	}
	if strings.Contains(raw, "./ratchet.exe") || strings.Contains(raw, " ratchet.exe") {
		t.Fatalf("release workflow must not execute ratchet.exe")
	}
}

func requirePublicModuleWorkflow(t *testing.T, workflow workflowFile) {
	t.Helper()
	for _, violation := range publicModuleWorkflowViolations(workflow) {
		t.Error(violation)
	}
}

func publicModuleWorkflowViolations(workflow workflowFile) []string {
	var violations []string
	checkEnv := func(where string, env map[string]string) {
		for key, value := range env {
			switch strings.ToUpper(key) {
			case "GOPRIVATE", "GONOPROXY", "GONOSUMDB", "GONOSUMCHECK", "GOINSECURE":
				if strings.TrimSpace(value) != "" && value != "none" {
					violations = append(violations, where+" contains a public module verification bypass: "+key)
				}
			case "GOSUMDB":
				if value != "" && value != "sum.golang.org" {
					violations = append(violations, where+" overrides the public checksum database")
				}
			}
		}
	}
	checkEnv("workflow", workflow.Env)
	for name, job := range workflow.Jobs {
		checkEnv(name, job.Env)
		for _, step := range job.Steps {
			checkEnv(name+"/"+step.Name, step.Env)
			if step.Name == "Configure Git for private modules" ||
				strings.Contains(strings.ToLower(step.Run), "insteadof") ||
				strings.Contains(strings.ToLower(step.With["script"]), "insteadof") {
				violations = append(violations, name+" contains a Git credential URL rewrite")
			}
			if step.Uses == "actions/setup-go@v7" && step.With["go-version"] != "1.27.5" {
				violations = append(violations, name+" does not use the qualified Go compiler")
			}
		}
	}
	return violations
}

func TestPublicModuleWorkflowViolations(t *testing.T) {
	for _, tc := range []struct {
		name   string
		env    map[string]string
		jobEnv map[string]string
		step   workflowStep
		want   bool
	}{
		{name: "public", step: workflowStep{Uses: "actions/setup-go@v7", With: map[string]string{"go-version": "1.27.5"}}},
		{name: "scoped tap token", jobEnv: map[string]string{"GH_TOKEN": "synthetic"}, step: workflowStep{Name: "Clone Homebrew tap", Run: "gh repo clone GoCodeAlone/homebrew-tap", Env: map[string]string{"HOMEBREW_TAP_TOKEN": "synthetic"}}},
		{name: "wildcard private", env: map[string]string{"GOPRIVATE": "github.com/GoCodeAlone/*"}, want: true},
		{name: "checksum exemption", jobEnv: map[string]string{"GONOSUMCHECK": "github.com/GoCodeAlone/*"}, want: true},
		{name: "checksum off", step: workflowStep{Env: map[string]string{"GOSUMDB": "off"}}, want: true},
		{name: "credential rewrite", step: workflowStep{Run: "git config --global url.synthetic.insteadOf https://github.com/"}, want: true},
		{name: "legacy named credential step", step: workflowStep{Name: "Configure Git for private modules"}, want: true},
		{name: "old compiler", step: workflowStep{Uses: "actions/setup-go@v7", With: map[string]string{"go-version": "1.26"}}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := publicModuleWorkflowViolations(workflowFile{Env: tc.env, Jobs: map[string]workflowJob{"test": {Env: tc.jobEnv, Steps: []workflowStep{tc.step}}}})
			if (len(got) > 0) != tc.want {
				t.Fatalf("public module workflow violations = %v, want violation = %t", got, tc.want)
			}
		})
	}
}

func loadWorkflow(t *testing.T, rel string) workflowFile {
	t.Helper()
	return parseWorkflow(t, loadWorkflowRaw(t, rel))
}

func loadWorkflowRaw(t *testing.T, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), rel))
	if err != nil {
		t.Fatalf("read workflow %s: %v", rel, err)
	}
	return string(data)
}

func parseWorkflow(t *testing.T, raw string) workflowFile {
	t.Helper()
	var workflow workflowFile
	if err := yaml.Unmarshal([]byte(raw), &workflow); err != nil {
		t.Fatalf("parse workflow: %v", err)
	}
	return workflow
}

func requireJob(t *testing.T, workflow workflowFile, name string) workflowJob {
	t.Helper()
	job, ok := workflow.Jobs[name]
	if !ok {
		t.Fatalf("workflow missing job %q", name)
	}
	return job
}

func requireRun(t *testing.T, job workflowJob, name, contains string) {
	t.Helper()
	requireStep(t, job, func(step workflowStep) bool {
		return step.Name == name && (strings.Contains(step.Run, contains) || strings.Contains(step.With["script"], contains))
	}, name+" containing "+contains)
}

func requireGoReleaserStep(t *testing.T, job workflowJob, args string) {
	t.Helper()
	requireStep(t, job, func(step workflowStep) bool {
		return step.Uses == "goreleaser/goreleaser-action@v7" &&
			step.With["version"] == "v2.20.7" &&
			step.With["args"] == args
	}, "GoReleaser action args "+args)
}

func requireStep(t *testing.T, job workflowJob, match func(workflowStep) bool, description string) {
	t.Helper()
	for _, step := range job.Steps {
		if match(step) {
			return
		}
	}
	t.Fatalf("workflow job missing step: %s", description)
}

func requireWorkflowActionVersion(t *testing.T, workflow workflowFile, action, version string) {
	t.Helper()
	found := false
	for jobName, job := range workflow.Jobs {
		for _, step := range job.Steps {
			if !strings.HasPrefix(step.Uses, action+"@") {
				continue
			}
			found = true
			if step.Uses != action+"@"+version {
				t.Errorf("workflow job %q uses %q, want %s@%s", jobName, step.Uses, action, version)
			}
		}
	}
	if !found {
		t.Errorf("workflow missing action %s@%s", action, version)
	}
}

func requireTextOrder(t *testing.T, text, before, after string) {
	t.Helper()
	beforeIndex := strings.Index(text, before)
	if beforeIndex < 0 {
		t.Fatalf("workflow missing %q", before)
	}
	afterIndex := strings.Index(text, after)
	if afterIndex < 0 {
		t.Fatalf("workflow missing %q", after)
	}
	if beforeIndex >= afterIndex {
		t.Fatalf("workflow has %q after %q", before, after)
	}
}
