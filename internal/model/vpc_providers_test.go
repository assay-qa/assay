package model

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestVPCModelRoutingAzureOpenAIVLLMAndBedrockVertexEndpoints(t *testing.T) {
	var seenAzurePath, seenAzureKey, seenVLLMPath string

	azureSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAzurePath = r.URL.Path + "?" + r.URL.RawQuery
		seenAzureKey = r.Header.Get("api-key")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"content": `{"verdict":"PASS","confidence":0.95,"citedEvidenceIds":["ev_1"],"reasoning":"Badge rendered in VPC"}`}},
			},
			"usage": map[string]any{"prompt_tokens": 25, "completion_tokens": 12},
		})
	}))
	defer azureSrv.Close()

	vllmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenVLLMPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"content": `{"category":"UI_DRIFT","confidence":0.9,"summary":"Button selector drifted","citedEvidenceIds":["ev_2"],"isExpectationBroken":false,"recommendedNextAction":"Update locator"}`}},
			},
			"usage": map[string]any{"prompt_tokens": 40, "completion_tokens": 15},
		})
	}))
	defer vllmSrv.Close()

	t.Setenv("AZURE_TEST_KEY", "az-secret-test")
	t.Setenv("VLLM_TEST_KEY", "vllm-internal-key")

	cfgJSON := `{
	  "schemaVersion": "assay.config.v1",
	  "providers": {
	    "az_vpc": {
	      "type": "azure-openai",
	      "model": "gpt-4o",
	      "deployment": "assay-gpt4o",
	      "apiVersion": "2024-10-21",
	      "vpcEndpoint": "` + azureSrv.URL + `",
	      "apiKeyEnv": "AZURE_TEST_KEY"
	    },
	    "vllm_internal": {
	      "type": "vllm",
	      "model": "qwen2.5-vl-32b",
	      "vpcEndpoint": "` + vllmSrv.URL + `",
	      "apiKeyEnv": "VLLM_TEST_KEY",
	      "useJsonSchema": true
	    },
	    "bedrock_vpc": {
	      "type": "bedrock",
	      "model": "anthropic.claude-sonnet-4-5",
	      "region": "eu-central-1",
	      "vpcEndpoint": "https://vpce-123.bedrock-runtime.eu-central-1.vpce.amazonaws.com"
	    },
	    "vertex_psc": {
	      "type": "vertex",
	      "model": "gemini-2.5-flash",
	      "project": "ent-proj",
	      "location": "europe-west3",
	      "vpcEndpoint": "https://psc-vertex.internal.example"
	    }
	  },
	  "roles": {
	    "ROLE-04": { "primary": "az_vpc", "fallbacks": ["vllm_internal"] },
	    "ROLE-05": { "primary": "vllm_internal" }
	  }
	}`

	cfg, errs := ValidateConfigBytes([]byte(cfgJSON))
	if len(errs) > 0 {
		t.Fatalf("ValidateConfigBytes failed: %v", errs)
	}
	router, err := BuildRouterFromConfig(cfg)
	if err != nil {
		t.Fatalf("BuildRouterFromConfig: %v", err)
	}

	azRes, err := router.InvokeRole(context.Background(), InvokeRequest{
		RoleID:           RoleAssertionJudge,
		Origin:           "https://app.corp.internal",
		UserInstruction:  "Verify badge",
		ValidEvidenceIDs: map[string]bool{"ev_1": true},
	})
	if err != nil {
		t.Fatalf("Azure VPC invoke failed: %v", err)
	}
	if azRes.Provider != "azure-openai" || !strings.Contains(seenAzurePath, "/openai/deployments/assay-gpt4o/chat/completions") || seenAzureKey != "az-secret-test" {
		t.Fatalf("unexpected Azure VPC dispatch: res=%+v path=%s key=%s", azRes, seenAzurePath, seenAzureKey)
	}

	vlRes, err := router.InvokeRole(context.Background(), InvokeRequest{
		RoleID:           RoleFailureTriager,
		Origin:           "https://app.corp.internal",
		UserInstruction:  "Classify failure",
		ValidEvidenceIDs: map[string]bool{"ev_2": true},
	})
	if err != nil {
		t.Fatalf("vLLM VPC invoke failed: %v", err)
	}
	if vlRes.Provider != "vllm" || seenVLLMPath != "/v1/chat/completions" {
		t.Fatalf("unexpected vLLM VPC dispatch: res=%+v path=%s", vlRes, seenVLLMPath)
	}
}
