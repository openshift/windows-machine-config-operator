// wmco-tests-ext is the OTE (OpenShift Tests Extension) binary for WMCO.
// Tests are standard Ginkgo g.Describe/g.It blocks under ote/test/e2e/.
// BuildExtensionTestSpecsFromOpenShiftGinkgoSuite() discovers them automatically,
// so adding a new test only requires a new g.It block -- no registration code needed.
//
// References:
//   - OTE framework: https://github.com/openshift-eng/openshift-tests-extension
//   - Migration epic: https://issues.redhat.com/browse/WINC-1536
package main

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/openshift-eng/openshift-tests-extension/pkg/cmd"
	e "github.com/openshift-eng/openshift-tests-extension/pkg/extension"
	et "github.com/openshift-eng/openshift-tests-extension/pkg/extension/extensiontests"
	g "github.com/openshift-eng/openshift-tests-extension/pkg/ginkgo"
	"github.com/openshift/origin/test/extended/util"
	compat_otp "github.com/openshift/origin/test/extended/util/compat_otp"
	"github.com/spf13/cobra"
	"k8s.io/component-base/logs"
	framework "k8s.io/kubernetes/test/e2e/framework"

	_ "github.com/openshift/windows-machine-config-operator/ote/test/e2e"
	_ "github.com/openshift/windows-machine-config-operator/ote/test/e2e/byoh"
	_ "github.com/openshift/windows-machine-config-operator/ote/test/e2e/olm"
	_ "github.com/openshift/windows-machine-config-operator/ote/test/e2e/proxy"
	_ "github.com/openshift/windows-machine-config-operator/ote/test/e2e/storage"
	_ "github.com/openshift/windows-machine-config-operator/ote/test/e2e/tls"
)

const tlsAdherenceResourcePool = "wmco-tls-adherence"

// platformTagPattern matches the [platform:<name>] tags that limit a test to one or more clouds.
var platformTagPattern = regexp.MustCompile(`\[platform:([a-z]+)\]`)

func main() {
	util.InitStandardFlags()
	framework.AfterReadingAllFlags(&framework.TestContext)

	logs.InitLogs()
	defer logs.FlushLogs()

	registry := e.NewRegistry()
	ext := e.NewExtension("openshift", "payload", "windows-machine-config-operator")

	registerSuites(ext)

	allSpecs, err := g.BuildExtensionTestSpecsFromOpenShiftGinkgoSuite()
	if err != nil {
		panic(fmt.Errorf("couldn't build extension test specs from ginkgo: %w", err))
	}

	componentSpecs := allSpecs.Select(func(spec *et.ExtensionTestSpec) bool {
		for _, loc := range spec.CodeLocations {
			if strings.Contains(loc, "/test/e2e/") &&
				!strings.Contains(loc, "/go/pkg/mod/") &&
				!strings.Contains(loc, "/vendor/") {
				return true
			}
		}
		return false
	})

	componentSpecs.AddBeforeAll(func() {
		if err := compat_otp.InitTest(false); err != nil {
			panic(err)
		}
		util.WithCleanup(func() {})
	})

	componentSpecs.Walk(func(spec *et.ExtensionTestSpec) {
		for label := range spec.Labels {
			if strings.HasPrefix(label, "Platform:") {
				spec.Include(et.PlatformEquals(strings.TrimPrefix(label, "Platform:")))
			}
		}
		// A test may name several [platform:x] tags to run on any of them, so every match is
		// added as an alternative instead of narrowing the test to the last tag.
		for _, match := range platformTagPattern.FindAllStringSubmatch(spec.Name, -1) {
			spec.Include(et.PlatformEquals(match[1]))
		}
		// Disconnected-only tests carry the OTP "DisconnectedOnly" name tag and are selected the
		// same way as "ConnectedOnly" tests: by the jobs' suite and TEST_SKIPS. No WMCO job passes
		// --external-connectivity, so an environment selector here would silently drop the test
		// from the one job that should run it.
		spec.Lifecycle = et.LifecycleBlocking
		if strings.Contains(spec.Name, "[tls-adherence]") {
			if spec.Resources.ResourcePools == nil {
				spec.Resources.ResourcePools = map[string]int{}
			}
			spec.Resources.ResourcePools[tlsAdherenceResourcePool] = 1
		}
	})

	ext.AddSpecs(componentSpecs)
	registry.Register(ext)

	root := &cobra.Command{
		Use:   "wmco-tests-ext",
		Short: "WMCO OpenShift Tests Extension (OTE) binary",
		Long:  "Windows Machine Config Operator Tests",
	}
	root.AddCommand(cmd.DefaultExtensionCommands(registry)...)

	if err := func() error {
		return root.Execute()
	}(); err != nil {
		logs.FlushLogs()
		os.Exit(1)
	}
}

func registerSuites(ext *e.Extension) {
	// The byoh-pool specs perform several full WMCO bootstraps and deconfigurations
	// on one reserved host. The DNS cases can legitimately run past 45 minutes when
	// the same-job handoff pays a temporary pool-address bootstrap ahead of their
	// own two bootstraps, so the suite declares its own per-test budget instead of
	// inheriting the harness default: origin honors this timeout for every spec it
	// selects from the suite.
	byohPoolTestTimeout := 70 * time.Minute
	suites := []e.Suite{
		{
			Name:    "windows-machine-config-operator/conformance/parallel",
			Parents: []string{"openshift/conformance/parallel"},
			Qualifiers: []string{
				`name.contains("[Level0]") && !(name.contains("[Serial]") || name.contains("[Disruptive]"))`,
			},
		},
		{
			Name:    "windows-machine-config-operator/conformance/serial",
			Parents: []string{"openshift/conformance/serial"},
			Qualifiers: []string{
				`name.contains("[Level0]") && name.contains("[Serial]") && !name.contains("[Disruptive]")`,
			},
		},
		{
			Name:       "windows-machine-config-operator/disruptive",
			Parents:    []string{"openshift/disruptive"},
			Qualifiers: []string{`name.contains("[Disruptive]") && !name.contains("[BYOHPool]")`},
		},
		{
			Name:       "windows-machine-config-operator/proxy",
			Parents:    []string{"openshift/disruptive"},
			Qualifiers: []string{`name.contains("[node-proxy]")`},
		},
		{
			Name:          "windows-machine-config-operator/tls-adherence",
			Parents:       []string{"openshift/disruptive"},
			Qualifiers:    []string{`name.contains("[tls-adherence]")`},
			ResourcePools: map[string]int{tlsAdherenceResourcePool: 1},
		},
		{
			Name:       "windows-machine-config-operator/non-disruptive",
			Qualifiers: []string{`!name.contains("[Disruptive]")`},
		},
		// release-verification keeps release validation focused on stable Smokerun
		// coverage while excluding upgrade/connected/disruptive/serial scopes.
		{
			Name:       "windows-machine-config-operator/release-verification",
			Qualifiers: []string{`name.contains("Smokerun") && !name.contains("ChkUpgrade") && !name.contains("ConnectedOnly") && !name.contains("[Disruptive]") && !name.contains("[Serial]")`},
		},
		{
			Name:        "windows-machine-config-operator/byoh-pool",
			Qualifiers:  []string{`name.contains("[BYOHPool]")`},
			TestTimeout: &byohPoolTestTimeout,
		},
		{
			Name:       "windows-machine-config-operator/smokerun",
			Qualifiers: []string{`name.contains("Smokerun")`},
		},
		{
			Name: "windows-machine-config-operator/all",
		},
	}
	for _, suite := range suites {
		ext.AddSuite(suite)
	}
}
