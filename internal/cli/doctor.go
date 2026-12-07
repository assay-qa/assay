package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/assay-qa/assay/internal/driver"
	"github.com/assay-qa/assay/internal/model"
)

const doctorProbeTimeout = 3 * time.Second

// LookPathFunc abstracts exec.LookPath so doctor checks can be unit tested cleanly.
type LookPathFunc func(file string) (string, error)

// CheckResult captures a single prerequisite check in `assay doctor`.
type CheckResult struct {
	Name     string `json:"name"`
	Required bool   `json:"required"`
	Found    bool   `json:"found"`
	Path     string `json:"path,omitempty"`
	Version  string `json:"version,omitempty"`
	Healthy  *bool  `json:"healthy,omitempty"`
	Details  string `json:"details,omitempty"`
	Hint     string `json:"hint,omitempty"`
}

// ProviderDoctorCheck summarizes readiness for one configured Model SPI provider.
type ProviderDoctorCheck struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Model   string `json:"model,omitempty"`
	BaseURL string `json:"baseUrl,omitempty"`
	Ready   bool   `json:"ready"`
	Detail  string `json:"detail,omitempty"`
}

// ModelSPIDoctorReport summarizes `assay.config.json` validation and provider readiness.
type ModelSPIDoctorReport struct {
	ConfigPath string                `json:"configPath"`
	Valid      bool                  `json:"valid"`
	Error      string                `json:"error,omitempty"`
	Providers  []ProviderDoctorCheck `json:"providers,omitempty"`
}

// DoctorReport summarizes host readiness for Assay drivers and evidence capture.
type DoctorReport struct {
	Ready    bool                  `json:"ready"`
	Checks   []CheckResult         `json:"checks"`
	ModelSPI *ModelSPIDoctorReport `json:"modelSpi,omitempty"`
}

func runDoctor(args []string, stdout, stderr io.Writer, deps Dependencies) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	jsonOut := fs.Bool("json", false, "Output machine-readable JSON")
	configPath := fs.String("config", "", "Optional assay.config.json path for Model SPI connectivity check")
	if err := fs.Parse(args); err != nil {
		return ExitConfigOrInfra
	}

	targets := []struct {
		name     string
		required bool
		hint     string
	}{
		{
			name:     "agent-browser",
			required: true,
			hint:     "Install web driver: npm install -g agent-browser",
		},
		{
			name:     "agent-desktop",
			required: false,
			hint:     "Optional (required for desktop/hybrid-electron): npm install -g agent-desktop",
		},
		{
			name:     "ffmpeg",
			required: false,
			hint:     "Optional (required for video & masked screenshot evidence): install ffmpeg on PATH",
		},
	}

	report := DoctorReport{
		Ready:  true,
		Checks: make([]CheckResult, 0, len(targets)),
	}
	for _, tgt := range targets {
		resolved, err := deps.LookPath(tgt.name)
		found := err == nil && resolved != ""
		if tgt.required && !found {
			report.Ready = false
		}
		res := CheckResult{
			Name:     tgt.name,
			Required: tgt.required,
			Found:    found,
			Path:     resolved,
		}
		if !found {
			res.Hint = tgt.hint
		} else {
			probeDoctorBinary(&res, resolved, deps.DoctorRunner)
			if tgt.required && res.Healthy != nil && !*res.Healthy {
				report.Ready = false
			}
		}
		report.Checks = append(report.Checks, res)
	}

	if strings.TrimSpace(*configPath) != "" {
		spiReport := checkModelSPIConfig(strings.TrimSpace(*configPath), deps.DoctorHTTPClient)
		report.ModelSPI = &spiReport
		if !spiReport.Valid {
			report.Ready = false
		} else if len(spiReport.Providers) > 0 {
			anyReady := false
			for _, p := range spiReport.Providers {
				if p.Ready {
					anyReady = true
					break
				}
			}
			if !anyReady {
				report.Ready = false
			}
		}
	}

	if *jsonOut {
		if code := writeJSON(stdout, report); code != ExitOK {
			return code
		}
	} else {
		fmt.Fprintln(stdout, "Assay Host Readiness Check")
		for _, c := range report.Checks {
			status := "MISSING (optional)"
			if c.Found {
				status = fmt.Sprintf("OK (%s)", c.Path)
				if c.Version != "" {
					status += " [" + c.Version + "]"
				}
				if c.Healthy != nil && !*c.Healthy {
					status = fmt.Sprintf("UNHEALTHY (%s)", c.Path)
				}
			} else if c.Required {
				status = "MISSING (required)"
			}
			fmt.Fprintf(stdout, "  %-14s %s\n", c.Name+":", status)
			if c.Details != "" {
				fmt.Fprintf(stdout, "    detail: %s\n", c.Details)
			}
			if c.Hint != "" {
				fmt.Fprintf(stdout, "    -> %s\n", c.Hint)
			}
		}
		if report.ModelSPI != nil {
			if !report.ModelSPI.Valid {
				fmt.Fprintf(stdout, "  model-spi:     INVALID (%s)\n", report.ModelSPI.Error)
			} else {
				fmt.Fprintf(stdout, "  model-spi:     OK (%s)\n", report.ModelSPI.ConfigPath)
				for _, p := range report.ModelSPI.Providers {
					state := "NOT READY"
					if p.Ready {
						state = "READY"
					}
					fmt.Fprintf(stdout, "    - %-16s [%s/%s] %s (%s)\n", p.Name, p.Type, p.Model, state, p.Detail)
				}
			}
		}
	}

	if !report.Ready {
		return ExitConfigOrInfra
	}
	return ExitOK
}

func probeDoctorBinary(res *CheckResult, resolved string, runner driver.CommandRunner) {
	if runner == nil {
		info, err := os.Stat(resolved)
		if err != nil || info.IsDir() {
			return
		}
		runner = driver.DefaultCommandRunner
	}

	ctx, cancel := context.WithTimeout(context.Background(), doctorProbeTimeout)
	defer cancel()

	switch res.Name {
	case "agent-browser":
		out, err := runner(ctx, resolved, []string{"doctor", "--json"}, nil)
		if err == nil {
			ver, healthy, detail := parseDoctorJSONEnvelope(out)
			if ver != "" {
				res.Version = ver
			}
			res.Healthy = healthy
			res.Details = detail
		}
		if res.Version == "" {
			if vOut, vErr := runner(ctx, resolved, []string{"--version"}, nil); vErr == nil {
				res.Version = firstLineTrimmed(vOut.Stdout)
			}
		}
	case "agent-desktop":
		out, err := runner(ctx, resolved, []string{"status", "--json"}, nil)
		if err == nil {
			ver, healthy, detail := parseDoctorJSONEnvelope(out)
			if ver != "" {
				res.Version = ver
			}
			res.Healthy = healthy
			res.Details = detail
		}
		if res.Version == "" {
			if vOut, vErr := runner(ctx, resolved, []string{"--version"}, nil); vErr == nil {
				res.Version = firstLineTrimmed(vOut.Stdout)
			}
		}
	case "ffmpeg":
		if out, err := runner(ctx, resolved, []string{"-version"}, nil); err == nil {
			res.Version = firstLineTrimmed(out.Stdout)
			ok := out.ExitCode == 0
			res.Healthy = &ok
		}
	}
}

func parseDoctorJSONEnvelope(out driver.CommandOutput) (version string, healthy *bool, detail string) {
	raw := strings.TrimSpace(out.Stdout)
	if raw == "" {
		return "", nil, strings.TrimSpace(out.Stderr)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return firstLineTrimmed(raw), nil, ""
	}

	checkMap := m
	if dataMap, ok := m["data"].(map[string]any); ok {
		checkMap = dataMap
	}

	for _, k := range []string{"version", "cliVersion"} {
		if v, ok := checkMap[k].(string); ok && strings.TrimSpace(v) != "" {
			version = strings.TrimSpace(v)
			break
		}
	}
	if version == "" {
		if v, ok := m["version"].(string); ok {
			version = strings.TrimSpace(v)
		}
	}

	for _, k := range []string{"ready", "ok", "success"} {
		if b, ok := checkMap[k].(bool); ok {
			healthy = &b
			break
		}
		if b, ok := m[k].(bool); ok {
			healthy = &b
			break
		}
	}
	if healthy == nil && out.ExitCode == 0 {
		t := true
		healthy = &t
	}

	for _, k := range []string{"summary", "message", "status", "error"} {
		if s, ok := checkMap[k].(string); ok && strings.TrimSpace(s) != "" {
			detail = strings.TrimSpace(s)
			break
		}
	}
	return version, healthy, detail
}

func firstLineTrimmed(s string) string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return ""
	}
	if idx := strings.IndexAny(trimmed, "\r\n"); idx >= 0 {
		trimmed = trimmed[:idx]
	}
	return strings.TrimSpace(trimmed)
}

func checkModelSPIConfig(configPath string, httpClient *http.Client) ModelSPIDoctorReport {
	rep := ModelSPIDoctorReport{ConfigPath: configPath}
	cfg, err := model.LoadConfig(configPath)
	if err != nil {
		rep.Error = err.Error()
		return rep
	}
	if _, err := model.BuildRouterFromConfig(cfg); err != nil {
		rep.Error = err.Error()
		return rep
	}
	rep.Valid = true

	if httpClient == nil {
		httpClient = &http.Client{Timeout: 2 * time.Second}
	}

	names := make([]string, 0, len(cfg.Providers))
	for name := range cfg.Providers {
		names = append(names, name)
	}
	sort.Strings(names)

	rep.Providers = make([]ProviderDoctorCheck, 0, len(names))
	for _, name := range names {
		pc := cfg.Providers[name]
		rep.Providers = append(rep.Providers, checkOneProvider(name, pc, httpClient))
	}
	return rep
}

func checkOneProvider(name string, pc model.ProviderConfig, client *http.Client) ProviderDoctorCheck {
	typ := strings.ToLower(strings.TrimSpace(pc.Type))
	chk := ProviderDoctorCheck{
		Name:    name,
		Type:    pc.Type,
		Model:   pc.Model,
		BaseURL: pc.BaseURL,
	}

	switch typ {
	case "ollama", "vllm", "lmstudio":
		base := strings.TrimRight(strings.TrimSpace(pc.BaseURL), "/")
		if base == "" {
			if typ == "ollama" {
				base = "http://127.0.0.1:11434"
			} else {
				base = "http://127.0.0.1:8000"
			}
		}
		chk.BaseURL = base
		if _, err := url.ParseRequestURI(base); err != nil {
			chk.Detail = fmt.Sprintf("invalid baseUrl: %v", err)
			return chk
		}
		probeURL := strings.TrimSuffix(base, "/v1") + "/api/tags"
		if typ != "ollama" {
			if strings.HasSuffix(base, "/v1") {
				probeURL = base + "/models"
			} else {
				probeURL = base + "/v1/models"
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, probeURL, nil)
		resp, err := client.Do(req)
		if err != nil {
			chk.Detail = fmt.Sprintf("unreachable (%v)", err)
			return chk
		}
		_ = resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			chk.Ready = true
			chk.Detail = fmt.Sprintf("reachable (HTTP %d)", resp.StatusCode)
		} else {
			chk.Detail = fmt.Sprintf("endpoint returned HTTP %d", resp.StatusCode)
		}
		return chk

	case "bedrock":
		if envName := strings.TrimSpace(pc.APIKeyEnv); envName != "" {
			if strings.TrimSpace(os.Getenv(envName)) != "" {
				chk.Ready = true
				chk.Detail = fmt.Sprintf("env %s set", envName)
				return chk
			}
			chk.Detail = fmt.Sprintf("missing env %s", envName)
			return chk
		}
		if strings.TrimSpace(os.Getenv("AWS_BEARER_TOKEN_BEDROCK")) != "" {
			chk.Ready = true
			chk.Detail = "env AWS_BEARER_TOKEN_BEDROCK set"
			return chk
		}
		if strings.TrimSpace(os.Getenv("AWS_ACCESS_KEY_ID")) != "" && strings.TrimSpace(os.Getenv("AWS_SECRET_ACCESS_KEY")) != "" {
			chk.Ready = true
			chk.Detail = "env AWS_ACCESS_KEY_ID+AWS_SECRET_ACCESS_KEY set"
			return chk
		}
		chk.Detail = "missing env AWS_BEARER_TOKEN_BEDROCK or AWS_ACCESS_KEY_ID+AWS_SECRET_ACCESS_KEY"
		return chk

	default:
		candidates := providerKeyEnvCandidates(typ, pc.APIKeyEnv)
		for _, envName := range candidates {
			if strings.TrimSpace(os.Getenv(envName)) != "" {
				chk.Ready = true
				chk.Detail = fmt.Sprintf("env %s set", envName)
				return chk
			}
		}
		chk.Detail = fmt.Sprintf("missing env %s", strings.Join(candidates, " or "))
		return chk
	}
}

func providerKeyEnvCandidates(typ, explicit string) []string {
	if strings.TrimSpace(explicit) != "" {
		return []string{strings.TrimSpace(explicit)}
	}
	switch typ {
	case "gemini":
		return []string{"GEMINI_API_KEY"}
	case "vertex":
		return []string{"GEMINI_API_KEY", "VERTEX_API_KEY"}
	case "anthropic":
		return []string{"ANTHROPIC_API_KEY"}
	default:
		return []string{"OPENAI_API_KEY"}
	}
}

func writeJSON(w io.Writer, v any) int {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return ExitConfigOrInfra
	}
	return ExitOK
}
