package test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/open-policy-agent/frameworks/constraint/pkg/instrumentation"
	cmdutils "github.com/open-policy-agent/gatekeeper/v3/cmd/gator/util"
	celSchema "github.com/open-policy-agent/gatekeeper/v3/pkg/drivers/k8scel/schema"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/gator"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/gator/reader"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/gator/test"
	"github.com/open-policy-agent/gatekeeper/v3/pkg/util"
	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	examples = `# test a manifest containing Kubernetes objects, Constraint Templates, and Constraints
gator test --filename="manifest.yaml"

# test a directory
gator test --filename="config-and-policies/"

# Use multiple inputs
gator test --filename="manifest.yaml" --filename="templates-and-constraints/"

# Receive input from stdin
cat manifest.yaml | gator test

# Evaluate policies that use external data
gator test --filename="manifest.yaml" --enable-external-data --external-data-providers="providers.yaml"

# Output structured violations data
gator test --filename="manifest.yaml" --output=json`
)

var Cmd = &cobra.Command{
	Use:     "test",
	Short:   "test evaluates resources against policies as defined by constraint templates and constraints.",
	Example: examples,
	Run:     run,
	Args:    cobra.NoArgs,
}

var (
	flagFilenames             []string
	flagOutput                string
	flagIncludeTrace          bool
	flagGatherStats           bool
	flagImages                []string
	flagPlainHTTP             bool
	flagTempDir               string
	flagEnableK8sCel          bool
	flagDenyOnly              bool
	flagVerbose               bool
	flagEnableExternalData    bool
	flagExternalDataProviders []string
)

var flagDefaultFailurePolicyForK8sNativeValidation string

const (
	flagNameFilename  = "filename"
	flagNameOutput    = "output"
	flagNameImage     = "image"
	flagNamePlainHTTP = "plain-http"
	flagNameTempDir   = "tempdir"
	flagNameVerbose   = "verbose"

	stringJSON          = "json"
	stringYAML          = "yaml"
	stringHumanFriendly = "default"

	fourSpaceTab = "    "
)

func init() {
	Cmd.Flags().StringArrayVarP(&flagFilenames, flagNameFilename, "f", []string{}, "a file or directory containing Kubernetes resources.  Can be specified multiple times.")
	Cmd.Flags().StringVarP(&flagOutput, flagNameOutput, "o", "", fmt.Sprintf("Output format.  One of: %s|%s.", stringJSON, stringYAML))
	Cmd.Flags().BoolVarP(&flagIncludeTrace, "trace", "t", false, "include a trace for the underlying Constraint Framework evaluation.")
	Cmd.Flags().BoolVarP(&flagGatherStats, "stats", "", false, "include performance stats returned from the Constraint Framework.")
	Cmd.Flags().BoolVarP(&flagEnableK8sCel, "enable-k8s-native-validation", "", true, "enable the validating admission policy driver")
	Cmd.Flags().StringVar(&flagDefaultFailurePolicyForK8sNativeValidation, celSchema.DefaultFailurePolicyForK8sNativeValidationFlag, celSchema.DefaultFailurePolicyForK8sNativeValidationDefault, celSchema.DefaultFailurePolicyForK8sNativeValidationUsage)
	Cmd.Flags().StringArrayVarP(&flagImages, flagNameImage, "i", []string{}, "a URL to an OCI image containing policies. Can be specified multiple times.")
	Cmd.Flags().BoolVar(&flagPlainHTTP, flagNamePlainHTTP, false, "use plain HTTP for OCI image pulls (not recommended)")
	Cmd.Flags().StringVarP(&flagTempDir, flagNameTempDir, "d", "", fmt.Sprintf("Specifies the temporary directory to download and unpack images to, if using the --%s flag. Optional.", flagNameImage))
	Cmd.Flags().BoolVarP(&flagDenyOnly, "deny-only", "", false, "output only denied constraints")
	Cmd.Flags().BoolVarP(&flagVerbose, flagNameVerbose, "v", false, "print extended test output")
	Cmd.Flags().BoolVar(&flagEnableExternalData, "enable-external-data", false, "allow external_data() to contact explicitly configured HTTPS Providers")
	Cmd.Flags().StringArrayVar(&flagExternalDataProviders, "external-data-providers", nil, "trusted file or directory containing Provider resources; may be specified multiple times; requires --enable-external-data")
}

func run(_ *cobra.Command, _ []string) {
	if err := validateExternalDataFlags(flagEnableExternalData, flagExternalDataProviders); err != nil {
		cmdutils.ErrFatalf("%v", err)
	}
	if err := celSchema.SetDefaultFailurePolicyForK8sNativeValidation(flagDefaultFailurePolicyForK8sNativeValidation); err != nil {
		cmdutils.ErrFatalf("invalid default K8sNativeValidation failure policy: %v", err)
	}

	var opts []gator.Opt
	if flagEnableExternalData {
		providers, err := reader.ReadProviders(flagExternalDataProviders)
		if err != nil {
			cmdutils.ErrFatalf("reading external data Providers: %v", err)
		}
		opts = append(opts, gator.WithExternalDataProviders(providers...))
	}

	unstrucs, err := reader.ReadSources(flagFilenames, flagImages, flagTempDir, flagPlainHTTP)
	if err != nil {
		cmdutils.ErrFatalf("reading: %v", err)
	}
	if flagEnableExternalData {
		if err := rejectProviders(unstrucs); err != nil {
			cmdutils.ErrFatalf("reading: %v", err)
		}
	}
	if len(unstrucs) == 0 {
		cmdutils.ErrFatalf("no input data identified")
	}

	printBuf := gator.NewPrintBuffer(gator.DefaultPrintBufferLimit)

	if flagIncludeTrace {
		opts = append(opts, test.WithTrace())
	}
	if flagGatherStats {
		opts = append(opts, test.WithGatherStats())
	}
	if flagEnableK8sCel {
		opts = append(opts, test.WithK8sCEL(flagGatherStats))
	}
	if flagVerbose {
		opts = append(opts, gator.WithPrintHook(printBuf))
	}

	responses, err := test.Test(unstrucs, opts...)
	if err != nil {
		cmdutils.ErrFatalf("auditing objects: %v", err)
	}
	results := responses.Results()

	fmt.Print(formatOutput(flagOutput, results, responses.StatsEntries))

	if printBuf.Len() > 0 {
		fmt.Printf("\n%s\n", printBuf.String())
	}

	// Whether or not we return non-zero depends on whether we have a `deny`
	// enforcementAction on one of the violated constraints
	exitCode := 0
	if enforceableFailures(results) {
		exitCode = 1
	}
	os.Exit(exitCode)
}

func validateExternalDataFlags(enabled bool, paths []string) error {
	if enabled && len(paths) == 0 {
		return fmt.Errorf("--enable-external-data requires --external-data-providers")
	}
	if !enabled && len(paths) > 0 {
		return fmt.Errorf("--external-data-providers requires --enable-external-data=true")
	}
	for _, path := range paths {
		if path == "" {
			return fmt.Errorf("--external-data-providers path must not be empty")
		}
	}
	return nil
}

// rejectProviders returns an error if objs contains a Provider. Providers are
// read only from --external-data-providers.
func rejectProviders(objs []*unstructured.Unstructured) error {
	for _, obj := range objs {
		if reader.IsProvider(obj) {
			return fmt.Errorf("provider %q found in --filename, --image, or stdin input; Providers are read only from --external-data-providers, so move Provider files to a separate directory", obj.GetName())
		}
	}
	return nil
}

func formatOutput(flagOutput string, allResults []*test.GatorResult, stats []*instrumentation.StatsEntry) string {
	// non-nil, so the JSON output is [] rather than null when there are no results
	results := []*test.GatorResult{}
	for _, result := range allResults {
		if flagDenyOnly && !enforceableFailure(result) {
			continue
		}
		results = append(results, result)
	}
	switch strings.ToLower(flagOutput) {
	case stringJSON:
		var jsonB []byte
		var err error

		if stats != nil {
			statsAndResults := map[string]interface{}{"results": results, "stats": stats}
			jsonB, err = json.MarshalIndent(statsAndResults, "", fourSpaceTab)
			if err != nil {
				cmdutils.ErrFatalf("marshaling validation json results and stats: %v", err)
			}
		} else {
			jsonB, err = json.MarshalIndent(results, "", fourSpaceTab)
			if err != nil {
				cmdutils.ErrFatalf("marshaling validation json results: %v", err)
			}
		}

		return string(jsonB)
	case stringYAML:
		yamlResults := test.GetYamlFriendlyResults(results)
		var yamlb []byte

		if stats != nil {
			statsAndResults := map[string]interface{}{"results": yamlResults, "stats": stats}

			statsJSONB, err := json.Marshal(statsAndResults)
			if err != nil {
				cmdutils.ErrFatalf("pre-marshaling stats to json: %v", err)
			}

			statsAndResultsUnmarshalled := struct {
				Results []*test.YamlGatorResult
				Stats   []*instrumentation.StatsEntry
			}{}

			err = json.Unmarshal(statsJSONB, &statsAndResultsUnmarshalled)
			if err != nil {
				cmdutils.ErrFatalf("pre-unmarshaling stats from json: %v", err)
			}

			yamlb, err = yaml.Marshal(statsAndResultsUnmarshalled)
			if err != nil {
				cmdutils.ErrFatalf("marshaling validation yaml results and stats: %v", err)
			}
		} else {
			jsonb, err := json.Marshal(yamlResults)
			if err != nil {
				cmdutils.ErrFatalf("pre-marshaling results to json: %v", err)
			}

			unmarshalled := []*test.YamlGatorResult{}
			err = json.Unmarshal(jsonb, &unmarshalled)
			if err != nil {
				cmdutils.ErrFatalf("pre-unmarshaling results from json: %v", err)
			}

			yamlb, err = yaml.Marshal(unmarshalled)
			if err != nil {
				cmdutils.ErrFatalf("marshaling validation yaml results: %v", err)
			}
		}

		return string(yamlb)
	case stringHumanFriendly:
	default:
		var buf bytes.Buffer
		if len(results) > 0 {
			for _, result := range results {
				obj := fmt.Sprintf("%s/%s %s",
					result.ViolatingObject.GetAPIVersion(),
					result.ViolatingObject.GetKind(),
					result.ViolatingObject.GetName(),
				)
				if result.ViolatingObject.GetNamespace() != "" {
					obj = fmt.Sprintf("%s/%s %s/%s",
						result.ViolatingObject.GetAPIVersion(),
						result.ViolatingObject.GetKind(),
						result.ViolatingObject.GetNamespace(),
						result.ViolatingObject.GetName(),
					)
				}
				buf.WriteString(fmt.Sprintf("%s: [%q] Message: %q\n",
					obj,
					result.Constraint.GetName(),
					result.Msg,
				))

				if result.Trace != nil {
					buf.WriteString(fmt.Sprintf("Trace: %v", *result.Trace))
				}
			}
		}
		return buf.String()
	}

	return ""
}

func enforceableFailures(results []*test.GatorResult) bool {
	for _, result := range results {
		if enforceableFailure(result) {
			return true
		}
	}
	return false
}

func enforceableFailure(result *test.GatorResult) bool {
	if result.EnforcementAction == string(util.Deny) {
		return true
	}
	for _, action := range result.ScopedEnforcementActions {
		if action == string(util.Deny) {
			return true
		}
	}
	return false
}
