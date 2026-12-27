package olm

import (
	"fmt"
	"os"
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

	g.BeforeEach(func() {
		output, err := oc.AsAdmin().WithoutNamespace().Run("get").Args("infrastructure", "cluster", "-o=jsonpath={.status.platformStatus.type}").Output()
		o.Expect(err).NotTo(o.HaveOccurred())
		winc.IaasPlatform = strings.ToLower(output)
	})

	// author jfrancoa@redhat.com
	g.It("Longduration-Author:jfrancoa-NonPreRelease-Medium-37086-Install wmco in a namespace other than recommended [Serial][Disruptive][Timeout:60m]", func() {
		if winc.IsNone(oc) {
			g.Skip("Platform none does not support Machine API")
		}
		// The operator is reinstalled in the same namespace the workloads use, named after the test
		// case like every other migrated test, so the whole case owns one namespace.
		customNamespace := "winc-37086"

		// The CatalogSource and its index image are read before the uninstall so WMCO can be
		// reinstalled, and finally restored, from the same source without any FBC input.
		source, sourceNamespace, channel, installedByOLM, subscriptionErr := wmcoSubscription(oc, winc.WMCONamespace)
		o.Expect(subscriptionErr).NotTo(o.HaveOccurred())
		if !installedByOLM {
			g.Skip("WMCO is not installed from an OLM Subscription, skipping the namespace reinstall test")
		}
		// OLM serves a CatalogSource to Subscriptions in its own namespace, plus the global
		// openshift-marketplace namespace. WMCO CI installs the operator with
		// operator-sdk run packagemanifests, whose CatalogSource points at a registry server in the
		// operator namespace, so the reinstall needs a CatalogSource of its own in the target
		// namespace that points at that same registry. Without one the Subscription cannot resolve
		// the package once the original operator has been removed.
		originalSource, originalSourceNamespace := source, sourceNamespace
		catalogAddress, catalogImage := "", ""
		if sourceNamespace != winc.MarketplaceNamespace {
			var backingErr error
			catalogAddress, catalogImage, backingErr = catalogSourceBacking(oc, source, sourceNamespace)
			o.Expect(backingErr).NotTo(o.HaveOccurred())
			source = winc.ReinstallCatalogSource
			sourceNamespace = customNamespace
		}
		machineSetName := winc.GetWindowsMachineSetName(oc, winc.DefaultWindowsMS, winc.IaasPlatform, winc.GetAvailabilityZone(oc))
		originalReplicas, err := winc.GetMachineSetReplicas(oc, machineSetName)
		o.Expect(err).NotTo(o.HaveOccurred())
		privateKeyPath := winc.ExtractPrivateKeyToFile(oc)
		defer os.Remove(privateKeyPath)

		// Register the restore before mutating the cluster: a failed attempt must not leave the
		// cluster without an operator.
		defer func() {
			g.By("Restoring WMCO in its recommended namespace")
			// A cleanup failure must not stop the rest of the restore: the cluster would be left
			// without an operator or with the MachineSet at zero replicas.
			cleanupErr := uninstallWMCOWithError(oc, customNamespace, true)
			if cleanupErr != nil {
				e2e.Logf("Warning: failed to clean up %s: %v", customNamespace, cleanupErr)
			}
			installWMCO(oc, winc.WMCONamespace, originalSource, originalSourceNamespace, channel, privateKeyPath)
			winc.ScaleWindowsMachineSet(oc, machineSetName, 30, originalReplicas, false)
			winc.WaitForMachineSetNodesReady(oc, machineSetName, originalReplicas, 25*time.Minute)
			if cleanupErr != nil {
				e2e.Logf("Warning: cleanup of %s failed, the cluster may need manual cleanup: %v", customNamespace, cleanupErr)
			}
		}()

		g.By("Scaling down the Windows MachineSet to 0")
		winc.ScaleWindowsMachineSet(oc, machineSetName, 20, 0, false)

		g.By(fmt.Sprintf("Uninstalling WMCO from the recommended namespace %s", winc.WMCONamespace))
		uninstallWMCO(oc, winc.WMCONamespace, false)

		winc.CreateProject(oc, customNamespace)
		switch {
		case catalogAddress != "":
			g.By(fmt.Sprintf("Creating CatalogSource %s in %s from the CI registry", source, customNamespace))
			o.Expect(winc.CreateResourceFromString(oc, customNamespace,
				generateCatalogSourceYAML(source, customNamespace, catalogAddress, "Windows Machine Config Operator"))).
				NotTo(o.HaveOccurred())
			o.Expect(waitForCatalogSourceReady(oc, customNamespace, source, 5*time.Minute)).NotTo(o.HaveOccurred(),
				"CatalogSource %s did not become ready in namespace %s", source, customNamespace)
		case catalogImage != "":
			// A bundle install publishes its packages through an image-backed catalog. The copy keeps
			// that form: OLM cannot resolve the original, which lives outside openshift-marketplace.
			g.By(fmt.Sprintf("Creating image-backed CatalogSource %s in %s", source, customNamespace))
			o.Expect(winc.CreateResourceFromString(oc, customNamespace,
				generateCatalogSourceImageYAML(source, customNamespace, catalogImage, "Windows Machine Config Operator"))).
				NotTo(o.HaveOccurred())
			o.Expect(waitForCatalogSourceReady(oc, customNamespace, source, 5*time.Minute)).NotTo(o.HaveOccurred(),
				"CatalogSource %s did not become ready in namespace %s", source, customNamespace)
		}
		installWMCO(oc, customNamespace, source, sourceNamespace, channel, privateKeyPath)

		g.By("Force restarting WMCO to verify its RBAC works outside the recommended namespace")
		o.Expect(winc.ScaleDeployment(oc, winc.WMCODeploymentName, 0, customNamespace)).NotTo(o.HaveOccurred())
		o.Expect(winc.ScaleDeployment(oc, winc.WMCODeploymentName, 1, customNamespace)).NotTo(o.HaveOccurred())

		g.By("Scaling the Windows MachineSet up with WMCO running in the custom namespace")
		// The MachineSet's own nodes are counted, not every Windows node: the creation test
		// leaves its own MachineSet behind, and those nodes are Ready without any Machine of
		// this set having joined.
		winc.ScaleWindowsMachineSet(oc, machineSetName, 30, 2, false)
		winc.WaitForMachineSetNodesReady(oc, machineSetName, 2, 25*time.Minute)

		g.By("Scheduling Windows workloads with WMCO running in the custom namespace")
		// installWMCO already created this namespace with the pod security labels WMCO needs, so it is
		// not created again here.
		namespace := customNamespace
		defer winc.DeleteProject(oc, namespace)
		manifest := winc.GenerateWindowsWebServerYAML(winc.WindowsWebServerConfig{
			Name:      winc.WindowsWorkloads,
			Namespace: namespace,
			Image:     winc.WindowsDebugImage,
		})
		o.Expect(winc.CreateResourceFromString(oc, namespace, manifest)).NotTo(o.HaveOccurred())
		o.Expect(winc.WaitForDeploymentReady(oc, winc.WindowsWorkloads, namespace, 10*time.Minute)).NotTo(o.HaveOccurred())
		o.Expect(winc.ScaleDeployment(oc, winc.WindowsWorkloads, 10, namespace)).NotTo(o.HaveOccurred())
	})
})
