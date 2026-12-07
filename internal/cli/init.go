package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/assay-qa/assay/internal/model"
	"github.com/assay-qa/assay/internal/spec"
)

// InitReport summarizes the workspace files scaffolded or preserved by `assay init`.
type InitReport struct {
	Dir          string   `json:"dir"`
	Driver       string   `json:"driver"`
	CI           string   `json:"ci"`
	CreatedFiles []string `json:"createdFiles"`
	SkippedFiles []string `json:"skippedFiles,omitempty"`
}

func runInit(args []string, stdout, stderr io.Writer, _ Dependencies) int {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	driverFlag := fs.String("driver", "web", "Primary target driver (web|desktop|hybrid)")
	ciFlag := fs.String("ci", "github", "CI workflow template to generate (github|gitlab|jenkins|bitbucket|none)")
	dirFlag := fs.String("dir", ".", "Target workspace directory to initialize")
	force := fs.Bool("force", false, "Overwrite existing scaffolded files")
	jsonOut := fs.Bool("json", false, "Output machine-readable JSON")

	if err := fs.Parse(args); err != nil {
		return ExitConfigOrInfra
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "Usage: assay init [--driver web|desktop|hybrid] [--ci github|gitlab|jenkins|bitbucket|none] [--dir <path>] [--force] [--json]")
		return ExitConfigOrInfra
	}

	normalizedDriver, err := normalizeInitDriver(*driverFlag)
	if err != nil {
		fmt.Fprintf(stderr, "init: %v\n", err)
		return ExitConfigOrInfra
	}
	normalizedCI, err := normalizeInitCI(*ciFlag)
	if err != nil {
		fmt.Fprintf(stderr, "init: %v\n", err)
		return ExitConfigOrInfra
	}

	targetDir := strings.TrimSpace(*dirFlag)
	if targetDir == "" {
		targetDir = "."
	}

	type scaffoldFile struct {
		relPath string
		content []byte
		perm    os.FileMode
	}

	cfgBytes, err := marshalInitConfig()
	if err != nil {
		fmt.Fprintf(stderr, "init: build config template: %v\n", err)
		return ExitConfigOrInfra
	}
	specBytes, err := marshalInitStarterSpec(normalizedDriver)
	if err != nil {
		fmt.Fprintf(stderr, "init: build starter spec: %v\n", err)
		return ExitConfigOrInfra
	}

	files := []scaffoldFile{
		{relPath: "assay.config.json", content: cfgBytes, perm: 0o644},
		{relPath: filepath.Join("tests", "smoke.assay.json"), content: specBytes, perm: 0o644},
	}
	switch normalizedCI {
	case "github":
		files = append(files, scaffoldFile{
			relPath: filepath.Join(".github", "workflows", "assay.yml"),
			content: []byte(githubWorkflowTemplate()),
			perm:    0o644,
		})
	case "gitlab":
		files = append(files, scaffoldFile{
			relPath: ".gitlab-ci.yml",
			content: []byte(gitlabWorkflowTemplate()),
			perm:    0o644,
		})
	case "jenkins":
		files = append(files, scaffoldFile{
			relPath: "Jenkinsfile",
			content: []byte(jenkinsWorkflowTemplate()),
			perm:    0o644,
		})
	case "bitbucket":
		files = append(files, scaffoldFile{
			relPath: "bitbucket-pipelines.yml",
			content: []byte(bitbucketWorkflowTemplate()),
			perm:    0o644,
		})
	}

	rep := InitReport{
		Dir:          targetDir,
		Driver:       normalizedDriver,
		CI:           normalizedCI,
		CreatedFiles: []string{},
		SkippedFiles: []string{},
	}

	for _, f := range files {
		fullPath := filepath.Join(targetDir, f.relPath)
		if !*force {
			if _, statErr := os.Stat(fullPath); statErr == nil {
				rep.SkippedFiles = append(rep.SkippedFiles, filepath.ToSlash(f.relPath))
				continue
			}
		}
		if writeErr := writeFileAtomicCLI(fullPath, f.content, f.perm); writeErr != nil {
			fmt.Fprintf(stderr, "init: write %s: %v\n", fullPath, writeErr)
			return ExitConfigOrInfra
		}
		rep.CreatedFiles = append(rep.CreatedFiles, filepath.ToSlash(f.relPath))
	}

	if *jsonOut {
		return writeJSON(stdout, rep)
	}

	fmt.Fprintf(stdout, "Initialized Assay workspace in %s (driver=%s, ci=%s)\n", rep.Dir, rep.Driver, rep.CI)
	for _, p := range rep.CreatedFiles {
		fmt.Fprintf(stdout, "  create %s\n", p)
	}
	for _, p := range rep.SkippedFiles {
		fmt.Fprintf(stdout, "  skip   %s (already exists; pass --force to overwrite)\n", p)
	}
	return ExitOK
}

func normalizeInitDriver(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "web":
		return "web", nil
	case "desktop":
		return "desktop", nil
	case "hybrid", "hybrid-electron":
		return "hybrid-electron", nil
	default:
		return "", fmt.Errorf("unsupported --driver %q (expected web, desktop, or hybrid)", raw)
	}
}

func normalizeInitCI(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "github":
		return "github", nil
	case "gitlab":
		return "gitlab", nil
	case "jenkins":
		return "jenkins", nil
	case "bitbucket":
		return "bitbucket", nil
	case "none":
		return "none", nil
	default:
		return "", fmt.Errorf("unsupported --ci %q (expected github, gitlab, jenkins, bitbucket, or none)", raw)
	}
}

func marshalInitConfig() ([]byte, error) {
	cfg := model.Config{
		SchemaVersion: "assay.config.v1",
		Providers: map[string]model.ProviderConfig{
			"ollama-local": {
				Type:    "ollama",
				Model:   "qwen3.5:9b",
				BaseURL: "http://127.0.0.1:11434",
				Think:   false,
			},
			"openai-fallback": {
				Type:          "openai-compat",
				Model:         "gpt-4o-mini",
				BaseURL:       "https://api.openai.com/v1",
				APIKeyEnv:     "OPENAI_API_KEY",
				UseJSONSchema: true,
				Pricing: model.Pricing{
					InputPer1M:  0.15,
					OutputPer1M: 0.60,
				},
			},
		},
		Roles: map[model.RoleID]model.RoleRouteConfig{
			model.RolePlanner:        {Primary: "ollama-local", Fallbacks: []string{"openai-fallback"}},
			model.RoleActor:          {Primary: "ollama-local", Fallbacks: []string{"openai-fallback"}},
			model.RoleVisualVerifier: {Primary: "openai-fallback"},
			model.RoleAssertionJudge: {Primary: "ollama-local", Fallbacks: []string{"openai-fallback"}},
			model.RoleFailureTriager: {Primary: "ollama-local", Fallbacks: []string{"openai-fallback"}},
			model.RoleSelfHealer:     {Primary: "ollama-local", Fallbacks: []string{"openai-fallback"}},
			model.RoleCoverageMapper: {Primary: "ollama-local", Fallbacks: []string{"openai-fallback"}},
		},
		Budget: model.BudgetConfig{
			MaxUSDPerRun:     1.00,
			MaxTriagePerRun:  10,
			MaxTokensPerCall: model.DefaultMaxTokens,
		},
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

func marshalInitStarterSpec(drv string) ([]byte, error) {
	var starter spec.TestSpec
	switch drv {
	case "desktop":
		starter = spec.TestSpec{
			Schema:    "https://assay-qa.dev/schemas/assay.test.v1.json",
			SchemaVer: spec.SchemaVersionV1,
			ID:        "tst_desktop_smoke_01",
			Title:     "Desktop smoke check",
			Driver:    "desktop",
			Metadata: &spec.Metadata{
				ACRefs:       []string{"APP-1#AC-1"},
				Tags:         []string{"smoke", "desktop"},
				ReadOnlySafe: true,
			},
			Environment: &spec.Environment{
				AppName:         "SampleApp",
				CleanupCloseApp: true,
			},
			Steps: []spec.Step{
				{
					ID:             "step_1",
					Order:          1,
					Intent:         "Launch desktop application and verify main window is visible",
					DriverTarget:   "desktop",
					Action:         "launch",
					RequiresHeaded: true,
					Input:          &spec.StepInput{App: "SampleApp", WaitTreeMS: 5000},
					Assertions: []spec.Assertion{
						{
							ID:         "a1_window",
							Mode:       "hard",
							Kind:       "desktop_window_exists",
							Expected:   "SampleApp",
							ACClauseID: "APP-1#AC-1",
						},
					},
				},
			},
			Budget: &spec.Budget{MaxStepRetries: 1, TimeoutMS: 30000},
		}
	case "hybrid-electron":
		starter = spec.TestSpec{
			Schema:    "https://assay-qa.dev/schemas/assay.test.v1.json",
			SchemaVer: spec.SchemaVersionV1,
			ID:        "tst_hybrid_smoke_01",
			Title:     "Hybrid Electron webview and native smoke check",
			Driver:    "hybrid-electron",
			Metadata: &spec.Metadata{
				ACRefs:       []string{"HYB-1#AC-1"},
				Tags:         []string{"smoke", "hybrid"},
				ReadOnlySafe: true,
			},
			Environment: &spec.Environment{
				AppName:         "ElectronApp",
				BaseURLVar:      "BASE_URL",
				AllowedDomains:  []string{"127.0.0.1", "localhost"},
				CleanupCloseApp: true,
			},
			Steps: []spec.Step{
				{
					ID:           "step_1",
					Order:        1,
					Intent:       "Launch Electron app with isolated CDP port",
					DriverTarget: "desktop",
					Action:       "launch_cdp",
					Input:        &spec.StepInput{App: "ElectronApp", WaitTreeMS: 10000},
					Assertions: []spec.Assertion{
						{
							ID:         "a1_window",
							Mode:       "hard",
							Kind:       "desktop_window_exists",
							Expected:   "ElectronApp",
							ACClauseID: "HYB-1#AC-1",
						},
					},
				},
				{
					ID:           "step_2",
					Order:        2,
					Intent:       "Verify webview root loads with zero console errors",
					DriverTarget: "web",
					Action:       "open",
					Input:        &spec.StepInput{URL: "{{BASE_URL}}/"},
					Assertions: []spec.Assertion{
						{
							ID:         "a2_console",
							Mode:       "hard",
							Kind:       "console_zero_errors",
							Expected:   true,
							ACClauseID: "HYB-1#AC-1",
						},
					},
				},
			},
			Budget: &spec.Budget{MaxStepRetries: 1, TimeoutMS: 30000},
		}
	default:
		starter = spec.TestSpec{
			Schema:    "https://assay-qa.dev/schemas/assay.test.v1.json",
			SchemaVer: spec.SchemaVersionV1,
			ID:        "tst_web_smoke_01",
			Title:     "Web application smoke check",
			Driver:    "web",
			Metadata: &spec.Metadata{
				ACRefs:       []string{"WEB-1#AC-1"},
				Tags:         []string{"smoke", "web"},
				ReadOnlySafe: true,
			},
			Environment: &spec.Environment{
				BaseURLVar:     "BASE_URL",
				AllowedDomains: []string{"127.0.0.1", "localhost"},
				NetworkMocks: []spec.NetworkMock{
					{
						URLPattern:    "**/analytics/**",
						Mode:          "abort",
						ResourceTypes: []string{"script", "xhr", "fetch"},
					},
				},
			},
			Steps: []spec.Step{
				{
					ID:           "step_1",
					Order:        1,
					Intent:       "Open home page and verify URL and zero console errors",
					DriverTarget: "web",
					Action:       "open",
					Input:        &spec.StepInput{URL: "{{BASE_URL}}/"},
					Assertions: []spec.Assertion{
						{
							ID:         "a1_url",
							Mode:       "hard",
							Kind:       "url_matches",
							Expected:   "**/*",
							ACClauseID: "WEB-1#AC-1",
						},
						{
							ID:         "a1_console",
							Mode:       "hard",
							Kind:       "console_zero_errors",
							Expected:   true,
							ACClauseID: "WEB-1#AC-1",
						},
					},
				},
			},
			Budget: &spec.Budget{MaxStepRetries: 2, TimeoutMS: 25000},
		}
	}

	b, err := json.MarshalIndent(starter, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

func githubWorkflowTemplate() string {
	return `name: Assay E2E

on:
  pull_request:
  push:
    branches: [main]

permissions:
  contents: read
  pull-requests: write

jobs:
  assay-e2e:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4

      - name: Run Assay E2E suite
        id: assay
        uses: assay-qa/action@v1
        with:
          suite: 'tests/**/*.assay.json'
          env: 'staging'
          parallel: '4'
          config: 'assay.config.json'
          triage-on-fail: 'true'
          post-pr-comment: 'true'
          allow-quarantined-pass: 'false'
`
}

func gitlabWorkflowTemplate() string {
	return `stages:
  - test

assay-e2e:
  stage: test
  image: ghcr.io/assay-qa/assay-runner:latest
  script:
    - assay validate assay.config.json tests/**/*.assay.json
    - |
      set +e
      assay run \
        --parallel 4 \
        --evidence-dir .assay/evidence \
        --triage \
        --config assay.config.json \
        --junit reports/junit.xml \
        --sarif reports/assay.sarif \
        --allow-quarantined-pass \
        "tests/**/*.assay.json"
      code=$?
      set -e
      if [ "$code" -eq 3 ]; then
        echo "Assay passed active tests; quarantined flaky tests failed (exit 3)."
        exit 0
      fi
      exit "$code"
  artifacts:
    when: always
    reports:
      junit: reports/junit.xml
    paths:
      - reports/
      - .assay/evidence/
`
}

func jenkinsWorkflowTemplate() string {
	return `pipeline {
  agent {
    docker {
      image 'ghcr.io/assay-qa/assay-runner:latest'
      args '--ipc=host'
    }
  }

  options {
    timestamps()
  }

  stages {
    stage('Validate Specs') {
      steps {
        sh 'assay validate assay.config.json tests/**/*.assay.json'
      }
    }

    stage('Assay E2E') {
      steps {
        script {
          def status = sh(
            script: '''
              assay run \
                --parallel 4 \
                --evidence-dir .assay/evidence \
                --history-db .assay/history.db \
                --triage \
                --config assay.config.json \
                --junit reports/junit.xml \
                --sarif reports/assay.sarif \
                --allow-quarantined-pass \
                "tests/**/*.assay.json"
            ''',
            returnStatus: true
          )
          if (status == 3) {
            echo 'Assay passed active tests; quarantined flaky tests failed (exit 3).'
          } else if (status != 0) {
            error("Assay E2E failed with exit code ${status}")
          }
        }
      }
    }
  }

  post {
    always {
      junit allowEmptyResults: true, testResults: 'reports/junit.xml'
      archiveArtifacts artifacts: 'reports/**,.assay/evidence/**,.assay/history.db', allowEmptyArchive: true
    }
  }
}
`
}

func bitbucketWorkflowTemplate() string {
	return `image: ghcr.io/assay-qa/assay-runner:latest

pipelines:
  default:
    - step:
        name: Assay E2E
        script:
          - assay validate assay.config.json tests/**/*.assay.json
          - |
            set +e
            assay run \
              --parallel 4 \
              --evidence-dir .assay/evidence \
              --history-db .assay/history.db \
              --triage \
              --config assay.config.json \
              --junit reports/junit.xml \
              --sarif reports/assay.sarif \
              --allow-quarantined-pass \
              "tests/**/*.assay.json"
            code=$?
            set -e
            if [ "$code" -eq 3 ]; then
              echo "Assay passed active tests; quarantined flaky tests failed (exit 3)."
              exit 0
            fi
            exit "$code"
        artifacts:
          - reports/**
          - .assay/evidence/**
          - .assay/history.db

  pull-requests:
    '**':
      - step:
          name: Assay PR E2E
          script:
            - assay validate assay.config.json tests/**/*.assay.json
            - |
              set +e
              assay run \
                --parallel 4 \
                --evidence-dir .assay/evidence \
                --history-db .assay/history.db \
                --triage \
                --config assay.config.json \
                --junit reports/junit.xml \
                --sarif reports/assay.sarif \
                --pr-summary reports/pr-summary.md \
                --allow-quarantined-pass \
                "tests/**/*.assay.json"
              code=$?
              set -e
              if [ "$code" -eq 3 ]; then
                echo "Assay passed active tests; quarantined flaky tests failed (exit 3)."
                exit 0
              fi
              exit "$code"
          artifacts:
            - reports/**
            - .assay/evidence/**
            - .assay/history.db
`
}

func writeFileAtomicCLI(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create directory %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-cli-*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
