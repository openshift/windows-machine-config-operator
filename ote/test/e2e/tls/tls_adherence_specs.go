package tls

import (
	"strings"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"
	compat_otp "github.com/openshift/origin/test/extended/util/compat_otp"
	e2e "k8s.io/kubernetes/test/e2e/framework"

	winc "github.com/openshift/windows-machine-config-operator/ote/test/e2e"
)

var _ = g.Describe("[OTP][sig-windows] Windows_Containers", func() {
	defer g.GinkgoRecover()

	oc := compat_otp.NewCLIWithoutNamespace("default")

	// author: rrasouli@redhat.com
	// Timeout budget: 5m deployment readiness + the conservative 22m restoration deadline = 27m.
	// The Origin runner reserves another 5m beyond Ginkgo for reporting and teardown.
	g.It("Author:rrasouli-Medium-90117-[tls-adherence]-WMCO metrics endpoint uses default Intermediate TLS profile [Timeout:35m][Serial][Disruptive]",
		g.SpecTimeout(30*time.Minute), func(ctx g.SpecContext) {

			g.By("Save original apiserver TLS configuration")
			origTLSProfile, err := oc.AsAdmin().WithoutNamespace().Run("get").Args(
				"apiserver/cluster", "-o=jsonpath={.spec.tlsSecurityProfile}").Output()
			o.Expect(err).NotTo(o.HaveOccurred())
			origAdherence, err := oc.AsAdmin().WithoutNamespace().Run("get").Args(
				"apiserver/cluster", "-o=jsonpath={.spec.tlsAdherence}").Output()
			o.Expect(err).NotTo(o.HaveOccurred())
			if origAdherence != "StrictAllComponents" {
				g.Skip("TLS adherence must be preconfigured as StrictAllComponents for this test")
			}
			if winc.TLSProfileType(origTLSProfile) != "Intermediate" {
				g.Skip("default profile test requires the API server TLS profile to be Intermediate")
			}
			e2e.Logf("Original TLS profile: %q, adherence: %q", origTLSProfile, origAdherence)

			defer func() {
				g.By("Restore original apiserver TLS configuration")
				o.Expect(winc.RestoreAPIServerTLSAndWait(oc, origAdherence, origTLSProfile, 0)).NotTo(o.HaveOccurred())
			}()

			g.By("Use preconfigured StrictAllComponents adherence")

			err = winc.WaitForDeploymentReady(oc, winc.WMCODeploymentName, winc.WMCONamespace, 5*time.Minute)
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By("Verify WMCO logs show TLS configuration loaded with Intermediate profile")
			logs, err := oc.AsAdmin().WithoutNamespace().Run("logs").Args(
				winc.WMCODeployment, "-n", winc.WMCONamespace).Output()
			o.Expect(err).NotTo(o.HaveOccurred())
			o.Expect(logs).To(o.ContainSubstring("TLS configuration loaded"),
				"WMCO logs should show TLS configuration was loaded")
			o.Expect(logs).To(o.ContainSubstring("VersionTLS12"),
				"Default Intermediate profile should use VersionTLS12")

			g.By("Verify Prometheus ServiceMonitor exists for WMCO metrics")
			smOutput, err := oc.AsAdmin().WithoutNamespace().Run("get").Args(
				"servicemonitor", "windows-exporter", "-n", winc.WMCONamespace).Output()
			o.Expect(err).NotTo(o.HaveOccurred())
			o.Expect(smOutput).To(o.ContainSubstring("windows-exporter"))
		})

	// author: rrasouli@redhat.com
	// Timeout budget: 11m optional alternate rollout + 15m target rollout/log/node checks +
	// 22m restoration = 48m. Ginkgo has 12m command overhead; the runner has another 5m.
	g.It("Author:rrasouli-Critical-90118-[tls-adherence]-WMCO pod restarts when APIServer TLS security profile changes [Timeout:65m][Serial][Disruptive]",
		g.SpecTimeout(60*time.Minute), func(ctx g.SpecContext) {

			g.By("Save original apiserver TLS configuration")
			origTLSProfile, err := oc.AsAdmin().WithoutNamespace().Run("get").Args(
				"apiserver/cluster", "-o=jsonpath={.spec.tlsSecurityProfile}").Output()
			o.Expect(err).NotTo(o.HaveOccurred())
			origAdherence, err := oc.AsAdmin().WithoutNamespace().Run("get").Args(
				"apiserver/cluster", "-o=jsonpath={.spec.tlsAdherence}").Output()
			o.Expect(err).NotTo(o.HaveOccurred())
			if origAdherence != "StrictAllComponents" {
				g.Skip("TLS adherence must be preconfigured as StrictAllComponents for this test")
			}

			windowsNodeCount := len(winc.GetWindowsHostNames(oc))

			defer func() {
				g.By("Restore original apiserver TLS configuration")
				o.Expect(winc.RestoreAPIServerTLSAndWait(oc, origAdherence, origTLSProfile, windowsNodeCount)).NotTo(o.HaveOccurred())
			}()

			g.By("Patch apiserver/cluster with Modern TLS security profile (TLS 1.3)")
			o.Expect(winc.EnsureTLSProfileDiffersFromTarget(oc, "Modern")).NotTo(o.HaveOccurred())
			profileStartTime := winc.GetWMCORestartState(oc)
			err = oc.AsAdmin().WithoutNamespace().Run("patch").Args("apiserver/cluster", "--type=merge",
				"-p", `{"spec":{"tlsSecurityProfile":{"type":"Modern","modern":{}}}}`).Execute()
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By("Wait for WMCO pod to restart after TLS profile change")
			restarted, restartErr := winc.CheckWMCORestarted(oc, profileStartTime)
			o.Expect(restartErr).NotTo(o.HaveOccurred(), "WMCO did not restart after profile change")
			o.Expect(restarted).To(o.BeTrue())
			err = winc.WaitForDeploymentReady(oc, winc.WMCODeploymentName, winc.WMCONamespace, 5*time.Minute)
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By("Verify new WMCO pod logs show TLS configuration with VersionTLS13")
			err = winc.WaitForWMCOManagerTLSLogs(oc, "VersionTLS13", 2*time.Minute)
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By("Verify Windows nodes remain Ready")
			if windowsNodeCount > 0 {
				winc.WaitWindowsNodesReady(oc, windowsNodeCount, 2*time.Minute)
			}
		})

	// author: rrasouli@redhat.com
	// Timeout budget: 2m checker + 11m optional alternate rollout + 11m Modern rollout +
	// 11m Old rollout + 22m restoration + 4m transport readiness = 61m.
	// Ginkgo has 9m command overhead; the runner has another 5m.
	g.It("Author:rrasouli-Longduration-Critical-90119-[tls-adherence]-WMCO metrics endpoint enforces updated TLS profile after pod restart [Timeout:75m][Slow][Serial][Disruptive]",
		g.SpecTimeout(70*time.Minute), func(ctx g.SpecContext) {

			g.By("Save original apiserver TLS configuration")
			origTLSProfile, err := oc.AsAdmin().WithoutNamespace().Run("get").Args(
				"apiserver/cluster", "-o=jsonpath={.spec.tlsSecurityProfile}").Output()
			o.Expect(err).NotTo(o.HaveOccurred())
			origAdherence, err := oc.AsAdmin().WithoutNamespace().Run("get").Args(
				"apiserver/cluster", "-o=jsonpath={.spec.tlsAdherence}").Output()
			o.Expect(err).NotTo(o.HaveOccurred())
			if origAdherence != "StrictAllComponents" {
				g.Skip("TLS adherence must be preconfigured as StrictAllComponents for this test")
			}
			windowsNodeCount := len(winc.GetWindowsHostNames(oc))

			checkerPod := winc.CreateTLSCheckerPod(oc)
			defer winc.DeleteTLSCheckerPod(oc, checkerPod)

			defer func() {
				o.Expect(winc.RestoreAPIServerTLSAndWait(oc, origAdherence, origTLSProfile, windowsNodeCount)).NotTo(o.HaveOccurred())
			}()

			g.By("Set Modern TLS profile with StrictAllComponents adherence")
			o.Expect(winc.EnsureTLSProfileDiffersFromTarget(oc, "Modern")).NotTo(o.HaveOccurred())
			wmcoStartTime := winc.GetWMCORestartState(oc)
			err = oc.AsAdmin().WithoutNamespace().Run("patch").Args("apiserver/cluster", "--type=merge",
				"-p", `{"spec":{"tlsSecurityProfile":{"type":"Modern","modern":{}}}}`).Execute()
			o.Expect(err).NotTo(o.HaveOccurred())

			// Verify the field was actually set (kubectl warnings don't cause errors)
			verifyAdherence, err := oc.AsAdmin().WithoutNamespace().Run("get").Args(
				"apiserver/cluster", "-o=jsonpath={.spec.tlsAdherence}").Output()
			o.Expect(err).NotTo(o.HaveOccurred())
			if verifyAdherence != "StrictAllComponents" {
				g.Skip("TLS adherence must be StrictAllComponents for this test")
			}

			g.By("Wait for WMCO pod to restart with Modern profile")
			restarted, restartErr := winc.CheckWMCORestarted(oc, wmcoStartTime)
			o.Expect(restartErr).NotTo(o.HaveOccurred())
			o.Expect(restarted).To(o.BeTrue())
			err = winc.WaitForDeploymentReady(oc, winc.WMCODeploymentName, winc.WMCONamespace, 5*time.Minute)
			o.Expect(err).NotTo(o.HaveOccurred())

			wmcoPodIP, err := winc.ReadyWMCOTLSEndpoint(ctx, oc, checkerPod)
			o.Expect(err).NotTo(o.HaveOccurred())
			e2e.Logf("WMCO pod IP: %s", wmcoPodIP)

			g.By("Verify TLS 1.2 connection is refused with Modern profile (TLS 1.3 only)")
			tls12Output, tlsErr := winc.RunTLSCheck(ctx, oc, checkerPod, wmcoPodIP, "9182", "-tls1_2")
			o.Expect(tlsErr).NotTo(o.HaveOccurred())
			o.Expect(winc.IsTLSTransportFailure(tls12Output)).To(o.BeFalse(), "TLS transport failure is not a protocol rejection")
			e2e.Logf("TLS 1.2 output: %s", tls12Output)
			o.Expect(tls12Output).To(o.SatisfyAny(
				o.ContainSubstring("wrong version number"),
				o.ContainSubstring("no protocols available"),
				o.ContainSubstring("alert protocol version"),
				o.ContainSubstring("SSL routines"),
			), "TLS 1.2 connection should be refused when Modern profile is active")

			g.By("Verify TLS 1.3 connection succeeds with Modern profile")
			tls13Output, tlsErr := winc.RunTLSCheck(ctx, oc, checkerPod, wmcoPodIP, "9182", "-tls1_3")
			o.Expect(tlsErr).NotTo(o.HaveOccurred())
			o.Expect(winc.IsTLSTransportFailure(tls13Output)).To(o.BeFalse())
			e2e.Logf("TLS 1.3 output: %s", tls13Output)
			o.Expect(tls13Output).To(o.ContainSubstring("TLSv1.3"),
				"TLS 1.3 connection should succeed when Modern profile is active")

			g.By("Switch to Old TLS profile")
			o.Expect(winc.EnsureTLSProfileDiffersFromTarget(oc, "Old")).NotTo(o.HaveOccurred())
			oldProfileTime := winc.GetWMCORestartState(oc)
			err = oc.AsAdmin().WithoutNamespace().Run("patch").Args("apiserver/cluster", "--type=merge",
				"-p", `{"spec":{"tlsSecurityProfile":{"type":"Old","old":{}}}}`).Execute()
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By("Wait for WMCO pod to restart with Old profile")
			restarted, restartErr = winc.CheckWMCORestarted(oc, oldProfileTime)
			o.Expect(restartErr).NotTo(o.HaveOccurred())
			o.Expect(restarted).To(o.BeTrue())
			err = winc.WaitForDeploymentReady(oc, winc.WMCODeploymentName, winc.WMCONamespace, 5*time.Minute)
			o.Expect(err).NotTo(o.HaveOccurred())

			wmcoPodIP, err = winc.ReadyWMCOTLSEndpoint(ctx, oc, checkerPod)
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By("Verify TLS 1.2 connection succeeds with Old profile")
			tls12OldOutput, tlsErr := winc.RunTLSCheck(ctx, oc, checkerPod, wmcoPodIP, "9182", "-tls1_2")
			o.Expect(tlsErr).NotTo(o.HaveOccurred())
			o.Expect(winc.IsTLSTransportFailure(tls12OldOutput)).To(o.BeFalse())
			e2e.Logf("TLS 1.2 (Old profile) output: %s", tls12OldOutput)
			o.Expect(tls12OldOutput).To(o.SatisfyAny(
				o.ContainSubstring("TLSv1.2"),
				o.ContainSubstring("Protocol  : TLSv1.2"),
			), "TLS 1.2 connection should succeed when Old profile is active")
		})

	// author: rrasouli@redhat.com
	// Timeout budget: 2m checker + 11m optional alternate rollout + 11m Custom rollout +
	// 22m restoration + 2m transport readiness = 48m. Ginkgo has 12m command overhead;
	// the runner has another 5m.
	g.It("Author:rrasouli-Medium-90120-[tls-adherence]-WMCO metrics endpoint enforces Custom TLS profile with specific cipher suites [Timeout:65m][Serial][Disruptive]",
		g.SpecTimeout(60*time.Minute), func(ctx g.SpecContext) {

			g.By("Save original apiserver TLS configuration")
			origTLSProfile, err := oc.AsAdmin().WithoutNamespace().Run("get").Args(
				"apiserver/cluster", "-o=jsonpath={.spec.tlsSecurityProfile}").Output()
			o.Expect(err).NotTo(o.HaveOccurred())
			origAdherence, err := oc.AsAdmin().WithoutNamespace().Run("get").Args(
				"apiserver/cluster", "-o=jsonpath={.spec.tlsAdherence}").Output()
			o.Expect(err).NotTo(o.HaveOccurred())
			if origAdherence != "StrictAllComponents" {
				g.Skip("TLS adherence must be preconfigured as StrictAllComponents for this test")
			}
			windowsNodeCount := len(winc.GetWindowsHostNames(oc))

			wmcoStartTime := winc.GetWMCORestartState(oc)

			checkerPod := winc.CreateTLSCheckerPod(oc)
			defer winc.DeleteTLSCheckerPod(oc, checkerPod)

			defer func() {
				o.Expect(winc.RestoreAPIServerTLSAndWait(oc, origAdherence, origTLSProfile, windowsNodeCount)).NotTo(o.HaveOccurred())
			}()

			g.By("Set Custom TLS profile with StrictAllComponents adherence")
			o.Expect(winc.EnsureTLSProfileDiffersFromTarget(oc, "Custom")).NotTo(o.HaveOccurred())
			wmcoStartTime = winc.GetWMCORestartState(oc)
			customPatch := `{"spec":{"tlsSecurityProfile":{"type":"Custom","custom":{"ciphers":["ECDHE-RSA-AES128-GCM-SHA256","ECDHE-ECDSA-AES128-GCM-SHA256"],"minTLSVersion":"VersionTLS12"}}}}`
			err = oc.AsAdmin().WithoutNamespace().Run("patch").Args("apiserver/cluster", "--type=merge",
				"-p", customPatch).Execute()
			o.Expect(err).NotTo(o.HaveOccurred())

			// Verify the field was actually set (kubectl warnings don't cause errors)
			verifyAdherence, err := oc.AsAdmin().WithoutNamespace().Run("get").Args(
				"apiserver/cluster", "-o=jsonpath={.spec.tlsAdherence}").Output()
			o.Expect(err).NotTo(o.HaveOccurred())
			if verifyAdherence != "StrictAllComponents" {
				g.Skip("TLS adherence must be StrictAllComponents for this test")
			}

			g.By("Wait for WMCO pod to restart with Custom profile")
			restarted, restartErr := winc.CheckWMCORestarted(oc, wmcoStartTime)
			o.Expect(restartErr).NotTo(o.HaveOccurred())
			o.Expect(restarted).To(o.BeTrue())
			err = winc.WaitForDeploymentReady(oc, winc.WMCODeploymentName, winc.WMCONamespace, 5*time.Minute)
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By("Verify WMCO logs show TLS configuration with custom cipher count")
			logs, err := oc.AsAdmin().WithoutNamespace().Run("logs").Args(
				winc.WMCODeployment, "-n", winc.WMCONamespace).Output()
			o.Expect(err).NotTo(o.HaveOccurred())
			o.Expect(logs).To(o.ContainSubstring("TLS configuration loaded"))

			wmcoPodIP, err := winc.ReadyWMCOTLSEndpoint(ctx, oc, checkerPod)
			o.Expect(err).NotTo(o.HaveOccurred())

			g.By("Verify the negotiated cipher is one of the two specified ciphers")
			tlsOutput, tlsErr := winc.RunTLSCheck(ctx, oc, checkerPod, wmcoPodIP, "9182", "-tls1_2")
			o.Expect(tlsErr).NotTo(o.HaveOccurred())
			o.Expect(winc.IsTLSTransportFailure(tlsOutput)).To(o.BeFalse())
			e2e.Logf("TLS check output: %s", tlsOutput)
			o.Expect(winc.IsAllowedCustomTLSCipher(tlsOutput)).To(o.BeTrue(),
				"Negotiated cipher should be one of the two specified custom ciphers")

			g.By("Check WMCO pod logs for any unsupported cipher warnings")
			if strings.Contains(logs, "unsupportedCiphers") {
				e2e.Logf("WMCO reported unsupported ciphers (informational)")
			}
		})
})
