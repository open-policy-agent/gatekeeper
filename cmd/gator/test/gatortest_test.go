package test

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/open-policy-agent/frameworks/constraint/pkg/types"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/gator/test"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/util"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Test_formatOutput makes sure that the formatted output of `gator test`
// is consitent as we iterate over the tool. The purpose of this test IS NOT
// testing the `gator test` results themselves.
func Test_formatOutput(t *testing.T) {
	constraintObj := &unstructured.Unstructured{}
	constraintObj.SetKind("kind")

	fooRes := types.Result{
		Target:     "foo",
		Constraint: constraintObj,
	}
	barObject := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"bar": "xyz",
		},
	}
	xyzTrace := "xyz"

	testCases := []struct {
		name           string
		inputFormat    string
		input          []*test.GatorResult
		expectedOutput string
	}{
		{
			name: "default output",
			// inputFormat: "default", // note that the inputFormat defaults to "default"
			input: []*test.GatorResult{{
				Result:          fooRes,
				ViolatingObject: barObject,
				Trace:           nil,
			}},
			expectedOutput: `/ : [""] Message: ""
`,
		},
		{
			name:        "yaml output",
			inputFormat: "YaML",
			input: []*test.GatorResult{{
				Result:          fooRes,
				ViolatingObject: barObject,
				Trace:           &xyzTrace,
			}},
			expectedOutput: `- result:
    target: foo
    msg: ""
    metadata: {}
    constraint:
        object:
            kind: kind
    enforcementaction: ""
    scopedenforcementactions: []
  violatingObject:
    bar: xyz
  trace: xyz
`,
		},
		{
			name:        "json output",
			inputFormat: "jSOn",
			input: []*test.GatorResult{{
				Result:          fooRes,
				ViolatingObject: barObject,
				Trace:           &xyzTrace,
			}},
			expectedOutput: `[
    {
        "target": "foo",
        "constraint": {
            "kind": "kind"
        },
        "violatingObject": {
            "bar": "xyz"
        },
        "trace": "xyz"
    }
]`,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			output := formatOutput(tc.inputFormat, tc.input, nil)
			if diff := cmp.Diff(tc.expectedOutput, output); diff != "" {
				t.Fatal(diff)
			}
		})
	}
}

// Test_formatOutputNoResultsJSON makes sure that `gator test -o json` prints
// an empty JSON array, not null, when there are no results.
func Test_formatOutputNoResultsJSON(t *testing.T) {
	for name, input := range map[string][]*test.GatorResult{
		"nil results":   nil,
		"empty results": {},
	} {
		t.Run(name, func(t *testing.T) {
			if got := formatOutput("json", input, nil); got != "[]" {
				t.Fatalf("got %q, want %q", got, "[]")
			}
		})
	}
}

// Test_enforcableFailures makes sure that the `gator test` is able to detect
// denied constraints when if found some.
func Test_enforcableFailures(t *testing.T) {
	testCases := []struct {
		name           string
		input          []*test.GatorResult
		expectedOutput bool
	}{
		{
			name: "don't fail on warn action",
			input: []*test.GatorResult{{
				Result: types.Result{
					EnforcementAction: string(util.Warn),
				},
			}},
			expectedOutput: false,
		},
		{
			name: "fail on deny action",
			input: []*test.GatorResult{{
				Result: types.Result{
					EnforcementAction: string(util.Deny),
				},
			}},
			expectedOutput: true,
		},
		{
			name: "fail if at least one scoped deny action",
			input: []*test.GatorResult{{
				Result: types.Result{
					EnforcementAction: string(util.Dryrun),
					ScopedEnforcementActions: []string{
						string(util.Scoped),
						string(util.Deny),
					},
				},
			}},
			expectedOutput: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if ok := enforceableFailures(tc.input); ok != tc.expectedOutput {
				t.Fatalf("unexpected output: %v", ok)
			}
		})
	}
}

func Test_validateExternalDataFlags(t *testing.T) {
	tests := []struct {
		name    string
		enabled bool
		paths   []string
		wantErr string
	}{
		{name: "disabled"},
		{name: "enabled without providers", enabled: true, wantErr: "--enable-external-data requires --external-data-providers"},
		{name: "providers without enable", paths: []string{"provider.yaml"}, wantErr: "--external-data-providers requires --enable-external-data=true"},
		{name: "empty provider path", enabled: true, paths: []string{""}, wantErr: "--external-data-providers path must not be empty"},
		{name: "enabled with providers", enabled: true, paths: []string{"provider.yaml"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateExternalDataFlags(tc.enabled, tc.paths)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || err.Error() != tc.wantErr {
				t.Fatalf("got error %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func Test_rejectProviders(t *testing.T) {
	pod := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "v1", "kind": "Pod"}}
	if err := rejectProviders([]*unstructured.Unstructured{pod}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	provider := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "externaldata.gatekeeper.sh/v1beta1",
		"kind":       "Provider",
		"metadata":   map[string]interface{}{"name": "untrusted"},
	}}
	err := rejectProviders([]*unstructured.Unstructured{pod, provider})
	want := `provider "untrusted" found in --filename, --image, or stdin input; Providers are read only from --external-data-providers`
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got error %v, want it to contain %q", err, want)
	}
}
