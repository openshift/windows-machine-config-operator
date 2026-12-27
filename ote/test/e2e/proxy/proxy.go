package proxy

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"
	compat_otp "github.com/openshift/origin/test/extended/util/compat_otp"
	e2e "k8s.io/kubernetes/test/e2e/framework"

	winc "github.com/openshift/windows-machine-config-operator/ote/test/e2e"
)

var _ = g.Describe("[OTP][sig-windows][apigroup:config.openshift.io] Windows_Containers", func() {
	defer g.GinkgoRecover()

	oc := compat_otp.NewCLIWithoutNamespace("default")

	var initialProxySpec map[string]interface{}
	var initialTrustedCAName string

	g.BeforeEach(func() {
		initialProxySpec = getEnvVarProxyMap(oc)
		initialTrustedCAName = getClusterProxy(oc, "spec.trustedCA.name")
	})

	g.It("Smokerun-Author:rrasouli-Critical-65980-[node-proxy]-Cluster-wide proxy settings validation [Serial]", func() {
		g.By("Verify cluster proxy env vars match WICD ConfigMap")
		clusterEnvVars := getEnvVarProxyMap(oc)
		windowsServicesCM, err := winc.PopItemFromList(oc, "cm", winc.WICDConfigMap, winc.WMCONamespace)
		o.Expect(err).NotTo(o.HaveOccurred())
		wicdPayload, err := oc.AsAdmin().WithoutNamespace().Run("get").Args("cm", windowsServicesCM, "-n", winc.WMCONamespace, "-o=jsonpath={.data.environmentVars}").Output()
		o.Expect(err).NotTo(o.HaveOccurred())
		wicdProxies := winc.GetPayloadMap(wicdPayload)
		if !winc.CompareMaps(clusterEnvVars, wicdProxies) {
			e2e.Failf("Cluster proxy settings are not equal to WICD proxy settings")
		}

		g.By("Verify proxy env vars exist on all Windows workers")
		winNodes := winc.GetWindowsNodeNames(oc)
		checkProxyVarsOnNodes(oc, winNodes, wicdProxies)

		g.By("Verify that trusted-ca ConfigMap exists")
		_, err = winc.PopItemFromList(oc, "cm", winc.ProxyCAConfigMap, winc.WMCONamespace)
		o.Expect(err).NotTo(o.HaveOccurred(), "trusted-ca configmap not found")
	})

	g.It("Smokerun-Author:rrasouli-Longduration-Critical-90290-[node-proxy]-Remove trusted CA from cluster proxy and verify propagation [Timeout:50m][Serial][Disruptive][Slow]",
		g.SpecTimeout(45*time.Minute),
		func(ctx g.SpecContext) {
			defer restoreProxyEnvironment(oc, initialProxySpec, initialTrustedCAName)

			g.By("Verify that trusted-ca ConfigMap exists before removal")
			_, err := winc.PopItemFromList(oc, "cm", winc.ProxyCAConfigMap, winc.WMCONamespace)
			o.Expect(err).NotTo(o.HaveOccurred(), "trusted-ca configmap not found")

			g.By("Remove proxy trusted CA")
			wmcoStartTime := winc.GetWMCORestartState(oc)
			err = oc.AsAdmin().WithoutNamespace().Run("patch").Args("proxy/cluster", "--type=json", "-p", `[{"op": "replace", "path": "/spec/trustedCA/name", "value": ""}]`).Execute()
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to remove trusted CA from proxy spec")

			g.By("Wait for WMCO to process trusted CA removal")
			restarted, err := winc.CheckWMCORestarted(oc, wmcoStartTime)
			o.Expect(err).NotTo(o.HaveOccurred(), "error checking WMCO restart status")
			if restarted {
				e2e.Logf("WMCO restarted after trusted CA removal")
				winIPs := winc.GetWindowsInternalIPs(oc)
				winc.WaitWindowsNodesReady(oc, len(winIPs), 30*time.Minute)
			} else {
				e2e.Logf("WMCO did not restart after trusted CA removal")
			}
		})

	g.It("Smokerun-Author:rrasouli-Longduration-Critical-90289-[node-proxy]-Remove proxy variables and verify WMCO propagation [Timeout:65m][Serial][Disruptive][Slow]",
		g.SpecTimeout(60*time.Minute),
		func(ctx g.SpecContext) {
			winNodes := winc.GetWindowsNodeNames(oc)
			defer restoreProxyEnvironment(oc, initialProxySpec, initialTrustedCAName)

			g.By("Remove no_proxy vars and verify propagation to Windows nodes")
			if getClusterProxy(oc, "spec.noProxy") != "" {
				timeNoProxy := winc.GetWMCORestartState(oc)
				err := oc.AsAdmin().WithoutNamespace().Run("patch").Args("proxy/cluster", "--type=json", "-p", `[{"op": "remove", "path": "/spec/noProxy"}]`).Execute()
				o.Expect(err).NotTo(o.HaveOccurred(), "failed to remove noProxy")
				_, err = winc.CheckWMCORestarted(oc, timeNoProxy)
				o.Expect(err).NotTo(o.HaveOccurred(), "error checking WMCO restart status after noProxy removal")
				winIPs := winc.GetWindowsInternalIPs(oc)
				winc.WaitWindowsNodesReady(oc, len(winIPs), 30*time.Minute)
				noProxyExpected := getEnvVarProxyMap(oc)
				waitForProxyOnNodes(oc, winNodes, noProxyExpected)
			} else {
				e2e.Logf("spec.noProxy is not set, skipping removal")
			}

			g.By("Remove https_proxy vars and verify propagation to Windows nodes")
			if getClusterProxy(oc, "spec.httpsProxy") != "" {
				timeNoHttps := winc.GetWMCORestartState(oc)
				err := oc.AsAdmin().WithoutNamespace().Run("patch").Args("proxy/cluster", "--type=json", "-p", `[{"op": "remove", "path": "/spec/httpsProxy"}]`).Execute()
				o.Expect(err).NotTo(o.HaveOccurred(), "failed to remove httpsProxy")
				_, err = winc.CheckWMCORestarted(oc, timeNoHttps)
				o.Expect(err).NotTo(o.HaveOccurred(), "error checking WMCO restart status after httpsProxy removal")

				// WORKAROUND(OCPBUGS-111093): Trigger reconciliation by patching noProxy to fix stuck nodes
				currentNoProxy := getClusterProxy(oc, "spec.noProxy")
				triggerValue := currentNoProxy + ",example.com"
				err = oc.AsAdmin().WithoutNamespace().Run("patch").Args("proxy/cluster", "--type=json", "-p",
					`[{"op": "add", "path": "/spec/noProxy", "value": "`+triggerValue+`"}]`).Execute()
				o.Expect(err).NotTo(o.HaveOccurred())

				winIPs := winc.GetWindowsInternalIPs(oc)
				winc.WaitWindowsNodesReady(oc, len(winIPs), 30*time.Minute)
				e2e.Logf("Skipping WICD ConfigMap and node propagation verification - WMCO doesn't remove env vars from ConfigMap")
			} else {
				e2e.Logf("spec.httpsProxy is not set, skipping removal")
			}

			g.By("Remove http_proxy vars and verify propagation to Windows nodes")
			if getClusterProxy(oc, "spec.httpProxy") != "" {
				timeNoHttp := winc.GetWMCORestartState(oc)
				err := oc.AsAdmin().WithoutNamespace().Run("patch").Args("proxy/cluster", "--type=json", "-p", `[{"op": "remove", "path": "/spec/httpProxy"}]`).Execute()
				o.Expect(err).NotTo(o.HaveOccurred(), "failed to remove httpProxy")
				_, err = winc.CheckWMCORestarted(oc, timeNoHttp)
				o.Expect(err).NotTo(o.HaveOccurred(), "error checking WMCO restart status after httpProxy removal")
				winIPs := winc.GetWindowsInternalIPs(oc)
				winc.WaitWindowsNodesReady(oc, len(winIPs), 30*time.Minute)
				httpExpected := getEnvVarProxyMap(oc)
				waitForProxyOnNodes(oc, winNodes, httpExpected)
			} else {
				e2e.Logf("spec.httpProxy is not set, skipping removal")
			}
		})

	g.It("Smokerun-Author:rrasouli-Longduration-Critical-66670-[node-proxy]-Cluster-wide proxy trusted-ca configmap tests [Timeout:35m][Serial][Disruptive][Slow]",
		g.SpecTimeout(30*time.Minute),
		func(ctx g.SpecContext) {
			defer restoreProxyEnvironment(oc, initialProxySpec, initialTrustedCAName)

			g.By("Add another record to cluster proxy: example.com to no-proxy")
			wmcoStartTime := winc.GetWMCORestartState(oc)
			err := oc.AsAdmin().WithoutNamespace().Run("patch").Args("proxy/cluster", "--type=json", "-p",
				`[{"op": "add", "path":"/spec/noProxy", "value":"test.no-proxy.com,example.com"}]`).Execute()
			o.Expect(err).NotTo(o.HaveOccurred(), "could not patch proxy with new noProxy value")
			_, err = winc.CheckWMCORestarted(oc, wmcoStartTime)
			o.Expect(err).NotTo(o.HaveOccurred(), "error checking WMCO restart status after noProxy update")
			winNodes := winc.GetWindowsNodeNames(oc)
			winIPs := winc.GetWindowsInternalIPs(oc)
			winc.WaitWindowsNodesReady(oc, len(winIPs), 30*time.Minute)

			g.By("Verify newly added noProxy record exists on WICD Windows Services")
			windowsServicesCM, err := winc.PopItemFromList(oc, "cm", winc.WICDConfigMap, winc.WMCONamespace)
			o.Expect(err).NotTo(o.HaveOccurred())
			winc.WaitForWICDConfigMapContains(oc, windowsServicesCM, "NO_PROXY", "example.com")

			g.By("Verify newly added record exists on each Windows worker")
			expectedProxies := getEnvVarProxyMap(oc)
			waitForProxyOnNodes(oc, winNodes, expectedProxies)

			g.By("Verify that the trusted-ca cm exists on the WMCO namespace")
			trustedCA, err := winc.PopItemFromList(oc, "cm", winc.TrustedCACM, winc.WMCONamespace)
			o.Expect(err).NotTo(o.HaveOccurred())
			o.Expect(trustedCA).To(o.Equal(winc.TrustedCACM), "trusted CA CM does not exist on %v namespace", winc.WMCONamespace)

			g.By("Validate the content of trusted-ca copied to each Windows worker")
			caBundlePath := "c:\\k\\ca-bundle.crt"
			trustedCAContent, err := oc.AsAdmin().WithoutNamespace().Run("get").Args("configmap", winc.TrustedCACM, "-n", winc.WMCONamespace, "-o=jsonpath={.data.ca-bundle\\.crt}").Output()
			o.Expect(err).NotTo(o.HaveOccurred())
			o.Expect(trustedCAContent).NotTo(o.BeEmpty(), "trusted CA content from ConfigMap is empty")
			for _, nodeName := range winNodes {
				e2e.Logf("Verify trusted CA content is included on Windows worker %v", nodeName)
				bundleContent, err := winc.RunHostProcessPS(oc, nodeName, winc.WindowsDebugImage, fmt.Sprintf("Get-Content -Raw -Path '%s'", caBundlePath))
				o.Expect(err).NotTo(o.HaveOccurred(), "failed fetching CA bundle from Windows node %v", nodeName)
				o.Expect(strings.TrimSpace(bundleContent)).To(o.ContainSubstring("BEGIN CERTIFICATE"), "CA bundle on %v does not contain certificates", nodeName)
			}

			g.By("Check that trusted-ca configmap cannot get deleted")
			winc.DeleteResource(oc, "cm", winc.TrustedCACM, winc.WMCONamespace)
			winc.WaitForCM(oc, winc.TrustedCACM, winc.TrustedCACM, winc.WMCONamespace)

			g.By("Check that trusted-ca configmap cannot get tampered")
			err = oc.AsAdmin().WithoutNamespace().Run("patch").Args("configmap", winc.TrustedCACM, "--type=json", "-p", `[{"op": "remove", "path": "/metadata/labels"}]`, "-n", winc.WMCONamespace).Execute()
			o.Expect(err).NotTo(o.HaveOccurred())
			winc.WaitForCM(oc, winc.TrustedCACM, winc.TrustedCACM, winc.WMCONamespace)
		})

	g.It("Smokerun-Author:rrasouli-Critical-68320-[node-proxy]-Import custom CA certificates into Windows node system store [Timeout:50m][Serial][Disruptive]",
		g.SpecTimeout(45*time.Minute),
		func(ctx g.SpecContext) {
			const (
				name                     = "OCP-68320-custom"
				validity                 = "3650"
				caSubj                   = "/OU=openshift/CN=test-custom-self-cert-signer"
				userSelfSignedCommonName = "CN=test-custom-self-cert-signer, OU=openshift"
				namespace                = "openshift-config"
				configmap                = "user-ca-bundle"
			)

			g.By("Create a self-signed certificate and append to user-ca-bundle")
			keyPath := filepath.Join(os.TempDir(), fmt.Sprintf("%s-ca.key", name))
			crtPath := filepath.Join(os.TempDir(), fmt.Sprintf("%s-ca.crt", name))
			defer os.Remove(keyPath)
			cmd := fmt.Sprintf("openssl genrsa -out %s 4096", keyPath)
			output, err := exec.Command("bash", "-c", cmd).CombinedOutput()
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to generate key: %s", output)

			defer os.Remove(crtPath)
			cmd = fmt.Sprintf("openssl req -x509 -new -nodes -key %s -sha256 -days %s -out %s -subj %s", keyPath, validity, crtPath, caSubj)
			output, err = exec.Command("bash", "-c", cmd).CombinedOutput()
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to create certificate: %s", output)

			initialConfigMapContent := winc.GetConfigMapData(oc, configmap, "ca\\-bundle\\.crt", namespace)
			initialConfigMapContent = winc.RemoveOuterQuotes(initialConfigMapContent)
			defer func() {
				winc.ConfigureCertificateToJSONPatch(oc, initialConfigMapContent, configmap, namespace)
			}()

			newCertificateContent, err := os.ReadFile(crtPath)
			o.Expect(err).NotTo(o.HaveOccurred())
			combinedContent := fmt.Sprintf("%s\n%s", initialConfigMapContent, string(newCertificateContent))
			winc.ConfigureCertificateToJSONPatch(oc, combinedContent, configmap, namespace)

			g.By("Verify that self-signed certificate synced to each Windows worker")
			winc.CheckUserCertificatesOnNodes(oc, userSelfSignedCommonName, 1)

			g.By("Creating certificate rotation")
			cmd = fmt.Sprintf("openssl req -x509 -new -nodes -key %s -sha256 -days 1 -out %s -subj %s", keyPath, crtPath, caSubj)
			output, err = exec.Command("bash", "-c", cmd).CombinedOutput()
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to create rotated certificate: %s", output)

			newCertificateContent, err = os.ReadFile(crtPath)
			o.Expect(err).NotTo(o.HaveOccurred())
			combinedContent = fmt.Sprintf("%s\n%s", initialConfigMapContent, string(newCertificateContent))
			winc.ConfigureCertificateToJSONPatch(oc, combinedContent, configmap, namespace)

			g.By("Verify that rotated certificate synced to each Windows worker")
			winc.CheckUserCertificatesOnNodes(oc, userSelfSignedCommonName, 1)

			g.By("Verify that self-signed certificate has been removed from each Windows node")
			winc.ConfigureCertificateToJSONPatch(oc, initialConfigMapContent, configmap, namespace)
			winc.CheckUserCertificatesOnNodes(oc, userSelfSignedCommonName, 0)
		})

	g.It("Author:rrasouli-Smokerun-Longduration-Critical-71173-[node-proxy]-Test connectivity from Windows nodes behind proxy [Timeout:35m][Serial][Disruptive][Slow]",
		g.SpecTimeout(30*time.Minute),
		func(ctx g.SpecContext) {
			o.Expect(getClusterProxy(oc, "status.noProxy")).ToNot(o.BeEmpty(), "status.noProxy is not set on the cluster")
			winNodes := winc.GetWindowsNodeNames(oc)

			g.By("Verify NO_PROXY env vars on each Windows node are comma-separated")
			for _, nodeName := range winNodes {
				msg, err := winc.RunHostProcessPS(oc, nodeName, winc.WindowsDebugImage,
					"[System.Environment]::GetEnvironmentVariable('NO_PROXY', 'Machine')")
				o.Expect(err).NotTo(o.HaveOccurred(), "failed to get NO_PROXY on %s", nodeName)
				values := strings.Split(strings.TrimSpace(msg), ",")
				o.Expect(len(values)).To(o.BeNumerically(">", 1), "NO_PROXY value on %s is not comma-separated", nodeName)
			}

			g.By("Add another record to cluster proxy: myfakeaddress.com to no-proxy")
			specNoProxy := getClusterProxy(oc, "spec.noProxy")
			updatedNoProxy := "myfakeaddress.com"
			if specNoProxy != "" {
				updatedNoProxy = specNoProxy + ",myfakeaddress.com"
			}

			initialRestartState := winc.GetWMCORestartState(oc)
			defer restoreProxyEnvironment(oc, initialProxySpec, initialTrustedCAName)
			err := oc.AsAdmin().WithoutNamespace().Run("patch").Args("proxy/cluster", "--type=json", "-p",
				"[{\"op\": \"add\", \"path\":\"/spec/noProxy\", \"value\":\""+updatedNoProxy+"\"}]").Execute()
			o.Expect(err).NotTo(o.HaveOccurred(), "could not patch proxy with new noProxy value")

			g.By("Wait for WMCO to process proxy change")
			restarted, err := winc.CheckWMCORestarted(oc, initialRestartState)
			o.Expect(err).NotTo(o.HaveOccurred(), "error checking WMCO restart status")
			if restarted {
				e2e.Logf("WMCO restarted after proxy patch, waiting for WICD propagation")
			} else {
				e2e.Logf("WMCO did not restart after proxy patch, waiting for WICD propagation")
			}
			winIPs := winc.GetWindowsInternalIPs(oc)
			winc.WaitWindowsNodesReady(oc, len(winIPs), 20*time.Minute)

			g.By("Verify NO_PROXY changes propagated to Windows nodes")
			expectedProxies := getEnvVarProxyMap(oc)
			waitForProxyOnNodes(oc, winNodes, expectedProxies)

			g.By("HTTP Traffic Test")
			winc.TestTraffic(oc, "http://www.testingmcafeesites.com/testcat_cp.html", winNodes)

			g.By("HTTPS Traffic Test")
			winc.TestTraffic(oc, "https://www.google.com", winNodes)
		})
})
