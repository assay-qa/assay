package spec

import (
	"path/filepath"
	"testing"
)

func TestValidateExampleSpecs(t *testing.T) {
	examples := []string{
		filepath.Join("..", "..", "examples", "web-checkout-promo.assay.json"),
		filepath.Join("..", "..", "examples", "hybrid-electron-export.assay.json"),
	}

	for _, path := range examples {
		s, err := LoadFile(path)
		if err != nil {
			t.Fatalf("LoadFile(%s) failed: %v", path, err)
		}
		if errs := Validate(s); len(errs) > 0 {
			t.Fatalf("Validate(%s) returned unexpected errors: %v", path, errs)
		}
	}
}

func TestValidateRejectsInvalidSpecs(t *testing.T) {
	badThreshold := 1.5
	cases := []struct {
		name string
		spec *TestSpec
		want string
	}{
		{
			name: "missing_schema_version",
			spec: &TestSpec{
				SchemaVer: "bad.v0",
				ID:        "t1",
				Title:     "Bad version",
				Driver:    "web",
				Steps:     []Step{{ID: "s1", Order: 1, Intent: "Open home", DriverTarget: "web", Action: "open"}},
			},
			want: "/schemaVersion",
		},
		{
			name: "missing_intent",
			spec: &TestSpec{
				SchemaVer: SchemaVersionV1,
				ID:        "t2",
				Title:     "Missing intent",
				Driver:    "web",
				Steps:     []Step{{ID: "s1", Order: 1, Intent: "  ", DriverTarget: "web", Action: "click"}},
			},
			want: "/steps/0/intent",
		},
		{
			name: "duplicate_step_ids",
			spec: &TestSpec{
				SchemaVer: SchemaVersionV1,
				ID:        "t3",
				Title:     "Dup IDs",
				Driver:    "desktop",
				Steps: []Step{
					{ID: "dup", Order: 1, Intent: "First", DriverTarget: "desktop", Action: "click"},
					{ID: "dup", Order: 2, Intent: "Second", DriverTarget: "desktop", Action: "click"},
				},
			},
			want: "/steps/1/id",
		},
		{
			name: "invalid_assertion_mode_and_threshold",
			spec: &TestSpec{
				SchemaVer: SchemaVersionV1,
				ID:        "t4",
				Title:     "Bad assertion",
				Driver:    "web",
				Steps: []Step{
					{
						ID:           "s1",
						Order:        1,
						Intent:       "Check banner",
						DriverTarget: "web",
						Action:       "open",
						Assertions: []Assertion{
							{ID: "a1", Mode: "fuzzy", Kind: "visual_judge", ConfidenceThreshold: &badThreshold},
						},
					},
				},
			},
			want: "/steps/0/assertions/0/mode",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			errs := Validate(tc.spec)
			if len(errs) == 0 {
				t.Fatalf("expected validation errors for %s, got none", tc.name)
			}
			found := false
			for _, e := range errs {
				if e.Path == tc.want {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("expected error path %q in %v", tc.want, errs)
			}
		})
	}
}

func TestValidateAuthLoginProfile(t *testing.T) {
	s := &TestSpec{
		SchemaVer: SchemaVersionV1,
		ID:        "t_auth_profile",
		Title:     "Auth login step accepts profile",
		Driver:    "web",
		Steps: []Step{
			{
				ID:           "step_1",
				Order:        1,
				Intent:       "Authenticate with saved profile",
				DriverTarget: "web",
				Action:       "auth_login",
				Input:        &StepInput{Profile: "customer-standard"},
			},
		},
	}
	if errs := Validate(s); len(errs) > 0 {
		t.Fatalf("expected auth_login step with profile to validate cleanly, got %v", errs)
	}
}
