package byoh

import (
	"context"
	"fmt"
	"os"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"
	compat_otp "github.com/openshift/origin/test/extended/util/compat_otp"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	e2e "k8s.io/kubernetes/test/e2e/framework"

	winc "github.com/openshift/windows-machine-config-operator/ote/test/e2e"
)

var _ = g.Describe("[sig-windows] Provisioner-supplied BYOH lifecycle", func() {
	oc := compat_otp.NewCLIWithoutNamespace("byoh-lifecycle")

	// This integration milestone is not the complete OCP-42484 workload/recovery case.
	g.It("Author:rrasouli-OCP-91035 BYOH host lifecycle verification [BYOHPool][Serial][Disruptive]", func(ctx g.SpecContext) {
		if !byohLifecycleOptIn(os.Getenv("TEST_SUITE")) {
			g.Skip("requires the dedicated provisioner-supplied BYOH job")
		}
		lifecycle, err := newSuppliedBYOHLifecycle(ctx, oc.AdminKubeClient().CoreV1())
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to initialize supplied BYOH lifecycle")
		e2e.Logf("BYOH lifecycle: test attempt started for host %s", lifecycle.address)
		g.DeferCleanup(func() {
			if !lifecycle.mutated {
				e2e.Logf("BYOH lifecycle: deferred cleanup skipped; no cleanup action taken for host %s", lifecycle.address)
				return
			}
			e2e.Logf("BYOH lifecycle: deferred cleanup started for host %s", lifecycle.address)
			// The context must cover the full withdrawal wait: WMCO's Node removal can
			// lag more than ten minutes behind the deconfiguration, and the deferred
			// cleanup's own budget is the only deadline that applies on this path.
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
			defer cancel()
			err := lifecycle.cleanup(cleanupCtx)
			e2e.Logf("BYOH lifecycle: deferred cleanup finished for host %s: %v", lifecycle.address, err)
			o.Expect(err).To(o.Succeed(), "selected host remains reserved for Terraform teardown on failure")
		})
		g.By("Prepare the supplied host for registration")
		o.Expect(lifecycle.prepareForRegistration(ctx)).To(o.Succeed(), "failed to deconfigure the initial registration")
		g.By("Register the same host and wait for a new Ready Node")
		o.Expect(lifecycle.register(ctx)).To(o.Succeed(), "failed to register the host by IP")
		g.By("Withdraw the test registration and verify cleanup")
		e2e.Logf("BYOH lifecycle: explicit cleanup started for host %s", lifecycle.address)
		o.Expect(lifecycle.cleanup(ctx)).To(o.Succeed(), "failed to deconfigure the test registration")
		e2e.Logf("BYOH lifecycle: explicit cleanup completed for host %s", lifecycle.address)
	}, g.SpecTimeout(55*time.Minute), g.FlakeAttempts(1))

	// The Machine API side of a private key change is covered by OCP-39640. This case runs only where no
	// Machine-backed Windows Node exists, so the key change affects BYOH Nodes alone.
	g.It("Author:rrasouli-OCP-44099 BYOH username annotation follows private key replacement [BYOHPool][Serial][Disruptive]", func(ctx g.SpecContext) {
		if !byohLifecycleOptIn(os.Getenv("TEST_SUITE")) {
			g.Skip("requires the dedicated provisioner-supplied BYOH job")
		}
		lifecycle, err := newSuppliedBYOHLifecycle(ctx, oc.AdminKubeClient().CoreV1())
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to initialize supplied BYOH lifecycle")
		e2e.Logf("BYOH key rotation: test attempt started for host %s", lifecycle.address)
		var rotation *byohKeyRotation
		// Registered first so it runs last, after the deferred key restore.
		g.DeferCleanup(func() {
			if !lifecycle.mutated {
				return
			}
			// Releasing ownership with the replacement key still installed would return a
			// key-mutated host to the pool, so retain the reservation until restore is confirmed.
			if rotation != nil && !rotation.restored {
				e2e.Logf("BYOH key rotation: key restoration not confirmed; retaining reservation for host %s", lifecycle.address)
				return
			}
			// The context must cover the full withdrawal wait behind the restore: the
			// deferred cleanup's own budget is the only deadline on this path.
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
			defer cancel()
			err := lifecycle.cleanup(cleanupCtx)
			e2e.Logf("BYOH key rotation: deferred host cleanup finished for host %s: %v", lifecycle.address, err)
			o.Expect(err).To(o.Succeed(), "selected host remains reserved for Terraform teardown on failure")
		})
		if lifecycle.node == nil || len(lifecycle.registrationAliases) > 0 {
			// The deconfigured retry host takes the ordinary preparation path; a
			// configured host adopted in the duplicate-registration window must
			// unwind BOTH registrations first (prepareForRegistration withdraws
			// the pool key silently and the alias fully), because this case
			// later deconfigures a single-registration host: a pool-only
			// withdrawal would strand behind the alias-held Node.
			g.By("Prepare the host for registration")
			o.Expect(lifecycle.prepareForRegistration(ctx)).To(o.Succeed(), "failed to prepare the host for registration")
			o.Expect(lifecycle.register(ctx)).To(o.Succeed(), "failed to register the host")
		} else {
			// The host is deconfigured at the end of this case, so cleanup must run from here on.
			lifecycle.mutated = true
		}

		rotation, err = newBYOHKeyRotation(ctx, oc.AdminKubeClient().CoreV1(), oc.AdminKubeClient().AppsV1(),
			oc.AdminDynamicClient(), lifecycle)
		o.Expect(err).NotTo(o.HaveOccurred(), "failed to initialize BYOH key rotation")
		// Registered before the restore so it runs after every restore attempt.
		g.DeferCleanup(func() { rotation.dispose() })
		g.DeferCleanup(func() {
			// The combined rotation cleanup first restores the original key (up to
			// its own restore wait) and then runs the deconfiguration and withdrawal
			// wait, so the budget must cover both, not one of them.
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 35*time.Minute)
			defer cancel()
			o.Expect(byohKeyRotationCleanup(cleanupCtx, lifecycle, rotation)).To(o.Succeed(),
				"BYOH key rotation cleanup must restore the original key and deconfigure the host")
		})

		g.By("Verify no Machine-backed Windows Node exists and BYOH Nodes reflect the original key")
		o.Expect(rotation.verifyPreconditions(ctx)).To(o.Succeed(), "preconditions for key rotation are not met")
		g.By("Authorize the replacement public key on the selected host only")
		o.Expect(rotation.authorizeReplacement(ctx)).To(o.Succeed(), "failed to authorize the replacement key on the selected host")
		g.By("Replace the private key and verify the public key hash and decrypted username annotations")
		o.Expect(rotation.rotate(ctx)).To(o.Succeed(), "failed to rotate the private key and update BYOH annotations")
		g.By("Verify WMCO-managed services on the selected host")
		o.Expect(lifecycle.assertHostConfigured(ctx)).To(o.Succeed(), "WMCO-managed services are not healthy on the selected host")
		g.By("Deconfigure the selected host, which requires WMCO SSH access with the replacement key")
		o.Expect(lifecycle.deconfigure(ctx)).To(o.Succeed(), "failed to deconfigure the selected host with the replacement key")
		lifecycle.cleanupDeconfigured = true
		g.By("Restore the original private key and verify the remaining BYOH Node annotations")
		o.Expect(rotation.restore(ctx)).To(o.Succeed(), "failed to restore the original key and annotations")
		g.By("Release the reservation; the key-mutated host stays allocated for Terraform teardown")
		o.Expect(lifecycle.cleanup(ctx)).To(o.Succeed(), "failed to release the reservation")
	}, g.SpecTimeout(55*time.Minute), g.FlakeAttempts(1))

	// The containerd directory hosts the mirror registry configuration, so with a
	// mirror set present the directory proves WMCO reconciled registry configuration
	// onto the host while it was configured, and its removal proves deconfiguration
	// unwound it.
	g.It("Author:rrasouli-OCP-82694 BYOH deconfiguration removes the containerd directory [BYOHPool][Serial][Disruptive]",
		g.SpecTimeout(55*time.Minute), g.FlakeAttempts(1), func(ctx g.SpecContext) {
			if !byohLifecycleOptIn(os.Getenv("TEST_SUITE")) {
				g.Skip("requires the dedicated provisioner-supplied BYOH job")
			}
			lifecycle, err := newSuppliedBYOHLifecycle(ctx, oc.AdminKubeClient().CoreV1())
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to initialize supplied BYOH lifecycle")
			e2e.Logf("BYOH containerd: test attempt started for host %s", lifecycle.address)

			dyn := oc.AdminDynamicClient()
			// Registered first so it runs last: the mirror set must stay present through deconfiguration.
			g.DeferCleanup(func() {
				cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
				defer cancel()
				err := dyn.Resource(byohIDMSGVR).Delete(cleanupCtx, byohContainerdIDMSName, metav1.DeleteOptions{})
				// NotFound is the already-clean result; any other failure leaves a
				// cluster-scoped object behind, so fail the suite instead of passing.
				if err != nil && !apierrors.IsNotFound(err) {
					e2e.Logf("BYOH containerd: failed to delete ImageDigestMirrorSet %s: %v", byohContainerdIDMSName, err)
					o.Expect(err).NotTo(o.HaveOccurred(), "failed to clean up the synthetic ImageDigestMirrorSet")
				}
			})
			g.DeferCleanup(func() {
				if !lifecycle.mutated {
					return
				}
				// Sized to cover the full withdrawal wait: the deferred cleanup is the
				// only deadline on this path.
				cleanupCtx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
				defer cancel()
				err := lifecycle.cleanup(cleanupCtx)
				e2e.Logf("BYOH containerd: deferred cleanup finished for host %s: %v", lifecycle.address, err)
				o.Expect(err).To(o.Succeed(), "selected host remains reserved for Terraform teardown on failure")
			})

			g.By("Reset the pre-registered host")
			o.Expect(lifecycle.prepareForRegistration(ctx)).To(o.Succeed(), "failed to deconfigure the initial registration")

			g.By("Apply the synthetic ImageDigestMirrorSet before registration")
			_, err = dyn.Resource(byohIDMSGVR).Create(ctx, byohContainerdIDMS(), metav1.CreateOptions{})
			if apierrors.IsAlreadyExists(err) {
				// The update must carry the stored resourceVersion; the freshly built object has none.
				current, getErr := dyn.Resource(byohIDMSGVR).Get(ctx, byohContainerdIDMSName, metav1.GetOptions{})
				if getErr != nil {
					err = getErr
				} else {
					wanted := byohContainerdIDMS()
					wanted.SetResourceVersion(current.GetResourceVersion())
					_, err = dyn.Resource(byohIDMSGVR).Update(ctx, wanted, metav1.UpdateOptions{})
				}
			}
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to apply the synthetic ImageDigestMirrorSet")

			g.By("Register the host so WMCO writes the containerd registry configuration")
			o.Expect(lifecycle.register(ctx)).To(o.Succeed(), "failed to register the host with the mirror set present")
			o.Expect(waitBYOHContainerdPath(ctx, lifecycle, true)).To(o.Succeed(), "containerd directory must exist while the host is configured")
			o.Expect(waitBYOHContainerdMirror(ctx, lifecycle)).To(o.Succeed(), "WMCO must reconcile the synthetic mirror onto the host")

			g.By("Deconfigure the host and verify the containerd directory is removed")
			o.Expect(lifecycle.deconfigure(ctx)).To(o.Succeed(), "failed to deconfigure the host")
			lifecycle.cleanupDeconfigured = true
			err = waitBYOHContainerdPath(ctx, lifecycle, false)
			if err != nil {
				// Reservation release is gated on proven cleanup: an unproven-clean
				// host must stay allocated for Terraform teardown instead.
				lifecycle.retainReservation = true
			}
			o.Expect(err).NotTo(o.HaveOccurred(), "containerd directory must be absent after deconfiguration")

			g.By("Release the reservation")
			o.Expect(lifecycle.cleanup(ctx)).To(o.Succeed(), "failed to release the reservation")
		})

	// OCP-42496 registers the reserved host through a DNS alias of its pool address
	// instead of the address itself, proves the DNS registration converged on the
	// same physical host, and serves a workload on it before deconfiguring. The
	// spec deadline equals the suite's 70-minute per-test budget: the worst case
	// -- a temporary pool-address bootstrap plus two full DNS registration and
	// withdrawal cycles, each with a 20-minute convergence wait -- cannot fit
	// under a tighter spec-level cap, and Ginkgo applies the earlier of the two
	// deadlines, so a smaller SpecTimeout would silently re-tighten the budget
	// the suite already declares.
	g.It("Author:rrasouli-OCP-42496 BYOH host is configurable through a DNS registration [BYOHPool][Serial][Disruptive]",
		g.SpecTimeout(70*time.Minute), g.FlakeAttempts(1), func(ctx g.SpecContext) {
			if !byohLifecycleOptIn(os.Getenv("TEST_SUITE")) {
				g.Skip("requires the dedicated provisioner-supplied BYOH job")
			}
			lifecycle, err := newSuppliedBYOHLifecycle(ctx, oc.AdminKubeClient().CoreV1())
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to initialize supplied BYOH lifecycle")
			e2e.Logf("BYOH DNS: test attempt started for host %s", lifecycle.address)
			// The deferred cleanup is registered before anything else can fail on
			// the fresh claim: even an attempt that cannot derive the alias unwinds
			// through the standard machinery instead of stranding the reservation.
			g.DeferCleanup(func() {
				// Sized to cover the full deferred flow: the direct deconfiguration
				// proof (up to 10 minutes) plus the withdrawal wait (up to 20
				// minutes) -- this context is the only deadline on this path.
				cleanupCtx, cancel := context.WithTimeout(context.Background(), 35*time.Minute)
				defer cancel()
				if !lifecycle.mutated {
					// An unmutated claim is not a no-op: a host received in the
					// released handoff shape is released back, any other received
					// shape stays claimed for the next same-job attempt, and the
					// choice is logged rather than skipped.
					err := lifecycle.releaseUnmutatedClaim(cleanupCtx)
					e2e.Logf("BYOH DNS: deferred unmutated-claim handling finished for host %s: %v", lifecycle.address, err)
					o.Expect(err).To(o.Succeed(), "unmutated claim handling failed")
					return
				}
				err := lifecycle.cleanup(cleanupCtx)
				e2e.Logf("BYOH DNS: deferred cleanup finished for host %s: %v", lifecycle.address, err)
				o.Expect(err).To(o.Succeed(), "selected host remains reserved for Terraform teardown on failure")
			})
			// The case's direct deconfiguration proof gates the ownership release in
			// the deferred path exactly as it does in the spec body.
			lifecycle.deconfiguredProof = func(ctx context.Context) error { return waitBYOHDeconfigured(ctx, lifecycle) }

			g.By("Derive the trusted DNS alias of the reserved host")
			dnsName, err := lifecycle.ensureHostDNSName(ctx)
			o.Expect(err).NotTo(o.HaveOccurred(), "the reserved host yielded no usable DNS alias")
			o.Expect(lifecycle.persistDNSAlias(ctx, dnsName)).To(o.Succeed(), "failed to record the DNS alias for later attempts")
			o.Expect(dnsName).NotTo(o.Equal(lifecycle.address), "the DNS registration must differ from the pool address")

			g.By("Withdraw the pool-address registration")
			o.Expect(lifecycle.prepareForRegistration(ctx)).To(o.Succeed(), "failed to deconfigure the pool-address registration")

			g.By("Register the host by its DNS name")
			o.Expect(lifecycle.registerKey(ctx, dnsName)).To(o.Succeed(), "failed to register the host by its DNS name")
			o.Expect(lifecycle.waitForDNSIdentity(ctx, dnsName)).To(o.Succeed(), "the DNS registration did not converge on the reserved host")
			dnsUID := lifecycle.node.UID

			g.By("Verify the hybrid overlay networks on the DNS-registered host")
			o.Expect(waitBYOHOverlayConfigured(ctx, lifecycle)).To(o.Succeed(), "the hybrid overlay networks were not configured through the DNS registration")

			g.By("Run a Windows workload on the DNS-registered worker")
			namespace := "winc-42496"
			deploymentName := "win-webserver"
			defer winc.DeleteProject(oc, namespace)
			winc.CreateProject(oc, namespace)
			manifest := winc.GenerateWindowsWebServerYAML(winc.WindowsWebServerConfig{
				Name:         deploymentName,
				Namespace:    namespace,
				Image:        winc.WindowsDebugImage,
				Replicas:     1,
				NodeSelector: "kubernetes.io/hostname: " + lifecycle.node.Name,
			})
			o.Expect(winc.CreateResourceFromString(oc, namespace, manifest)).To(o.Succeed(), "failed to create the Windows workload")
			o.Expect(winc.WaitForDeploymentReady(oc, deploymentName, namespace, 5*time.Minute)).To(o.Succeed(), "the Windows workload did not become ready")
			pods, err := oc.AdminKubeClient().CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: "app=" + deploymentName})
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to list the Windows workload pods")
			placed, podIP := false, ""
			for i := range pods.Items {
				if pods.Items[i].Spec.NodeName == lifecycle.node.Name {
					placed, podIP = true, pods.Items[i].Status.PodIP
				}
			}
			o.Expect(placed).To(o.BeTrue(), "the Windows workload is not running on the DNS-registered Node %s", lifecycle.node.Name)
			o.Expect(podIP).NotTo(o.BeEmpty(), "the Windows workload pod has no IP")
			// The page is polled until the listener serves it: readiness alone does
			// not prove the HTTP listener is up.
			page, err := waitForWorkloadPage(oc, podIP)
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to reach the Windows workload through the cluster network")
			o.Expect(page).To(o.ContainSubstring("Windows Container Web Server"), "the Windows workload did not serve its page")

			g.By("Remove the workload and deconfigure the DNS registration")
			winc.DeleteProject(oc, namespace)
			o.Expect(lifecycle.deconfigureKey(ctx, dnsName)).To(o.Succeed(), "failed to deconfigure the DNS registration")
			lifecycle.cleanupDeconfigured = true
			if err := waitBYOHDeconfigured(ctx, lifecycle); err != nil {
				// Reservation release is gated on proven cleanup: an unproven-clean
				// host must stay allocated for Terraform teardown instead.
				lifecycle.retainReservation = true
				o.Expect(err).NotTo(o.HaveOccurred(), "host cleanup was not proven after the DNS deconfiguration")
			}

			g.By("Re-register the host by DNS and verify a fresh Node UID")
			o.Expect(lifecycle.registerKey(ctx, dnsName)).To(o.Succeed(), "failed to re-register the host by DNS")
			o.Expect(lifecycle.waitForDNSIdentity(ctx, dnsName)).To(o.Succeed(), "the DNS re-registration did not converge on the reserved host")
			o.Expect(lifecycle.node.UID).NotTo(o.Equal(dnsUID), "the DNS re-registration reused the previous Node UID")
			o.Expect(lifecycle.node.UID).NotTo(o.Equal(lifecycle.initialUID), "the DNS re-registration reused the initial Node UID")

			g.By("Withdraw the DNS registration and release the reservation")
			o.Expect(lifecycle.deconfigureKey(ctx, dnsName)).To(o.Succeed(), "failed to withdraw the DNS re-registration")
			lifecycle.cleanupDeconfigured = true
			if err := waitBYOHDeconfigured(ctx, lifecycle); err != nil {
				lifecycle.retainReservation = true
				o.Expect(err).NotTo(o.HaveOccurred(), "host cleanup was not proven after the DNS re-registration withdrawal")
			}
			o.Expect(lifecycle.cleanup(ctx)).To(o.Succeed(), "failed to release the reservation")
		})

	// OCP-42516 registers the reserved host under its DNS alias while the
	// pool-address registration stays live. WMCO treats two records of one host
	// as one host: the dual state is a stable single bootstrap, so the spec
	// proves the Node keeps its identity while both keys are live, runs a
	// workload, and then withdraws the pool key with the Node surviving -- the
	// DNS key alone holds the host -- before the full deconfiguration.
	g.It("Author:rrasouli-OCP-42516 BYOH host registers with both IP and DNS [BYOHPool][Serial][Disruptive]",
		g.SpecTimeout(55*time.Minute), g.FlakeAttempts(1), func(ctx g.SpecContext) {
			if !byohLifecycleOptIn(os.Getenv("TEST_SUITE")) {
				g.Skip("requires the dedicated provisioner-supplied BYOH job")
			}
			lifecycle, err := newSuppliedBYOHLifecycle(ctx, oc.AdminKubeClient().CoreV1())
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to initialize supplied BYOH lifecycle")
			e2e.Logf("BYOH dual: test attempt started for host %s", lifecycle.address)
			// The duplicate-registration semantics apply to every mutation and to
			// the cleanup ordering from here on.
			lifecycle.duplicateRegistration = true
			lifecycle.deconfiguredProof = func(ctx context.Context) error { return waitBYOHDeconfigured(ctx, lifecycle) }
			g.DeferCleanup(func() {
				cleanupCtx, cancel := context.WithTimeout(context.Background(), 35*time.Minute)
				defer cancel()
				if !lifecycle.mutated {
					// An unmutated claim is treated explicitly, like the DNS case.
					err := lifecycle.releaseUnmutatedClaim(cleanupCtx)
					e2e.Logf("BYOH dual: deferred unmutated-claim handling finished for host %s: %v", lifecycle.address, err)
					o.Expect(err).To(o.Succeed(), "unmutated claim handling failed")
					return
				}
				err := lifecycle.cleanup(cleanupCtx)
				e2e.Logf("BYOH dual: deferred cleanup finished for host %s: %v", lifecycle.address, err)
				o.Expect(err).To(o.Succeed(), "selected host remains reserved for Terraform teardown on failure")
			})

			g.By("Derive the trusted DNS alias of the reserved host")
			dnsName, err := lifecycle.ensureHostDNSName(ctx)
			o.Expect(err).NotTo(o.HaveOccurred(), "the reserved host yielded no usable DNS alias")
			o.Expect(lifecycle.persistDNSAlias(ctx, dnsName)).To(o.Succeed(), "failed to record the DNS alias for later attempts")
			o.Expect(dnsName).NotTo(o.Equal(lifecycle.address), "the DNS registration must differ from the pool address")

			g.By("Register the host under both keys")
			registrations, err := lifecycle.registrationConfigMap(ctx)
			o.Expect(err).NotTo(o.HaveOccurred())
			if _, poolLive := registrations.Data[lifecycle.address]; !poolLive {
				// A deconfigured same-job handoff arrives without the pool
				// registration: re-establish it so the dual state is genuine --
				// both keys must be live simultaneously.
				o.Expect(lifecycle.registerKey(ctx, lifecycle.address)).To(o.Succeed(), "failed to re-establish the pool-address registration")
				registrations, err = lifecycle.registrationConfigMap(ctx)
				o.Expect(err).NotTo(o.HaveOccurred())
			}
			// The Node identity must survive the dual state untouched: capture the
			// pre-alias baseline so convergence, the stability window and the
			// survival window all compare against it. registerKey accepts a
			// retained identity in duplicate mode but would also accept a
			// replacement; the baseline makes a replacement during alias
			// insertion fail the spec instead of silently re-baselining.
			baselineNodeName, baselineNodeUID := lifecycle.node.Name, lifecycle.node.UID
			o.Expect(baselineNodeUID).NotTo(o.BeEmpty(), "the host must be a converged Ready Node before the alias registration")
			if _, dualLive := registrations.Data[dnsName]; dualLive {
				// A previous attempt of this spec already converged the dual state
				// before this attempt started.
				e2e.Logf("BYOH dual: resuming the converged dual registration of host %s", lifecycle.address)
				// registerKey is the only registration path that tracks the alias
				// for the cleanup: the resumed state must track it explicitly or
				// a later failure strands the DNS key on the host.
				lifecycle.trackResumedAlias(dnsName)
			} else {
				o.Expect(lifecycle.registerKey(ctx, dnsName)).To(o.Succeed(), "the duplicate registration did not converge")
				o.Expect(lifecycle.node.Name).To(o.Equal(baselineNodeName), "the duplicate registration must not replace the selected Node")
				o.Expect(lifecycle.node.UID).To(o.Equal(baselineNodeUID), "the duplicate registration must not replace the selected Node's identity")
			}
			o.Expect(lifecycle.waitForDNSIdentity(ctx, dnsName)).To(o.Succeed(), "the dual registration did not converge on the reserved host")
			registrations, err = lifecycle.registrationConfigMap(ctx)
			o.Expect(err).NotTo(o.HaveOccurred())
			o.Expect(registrations.Data[dnsName]).NotTo(o.BeEmpty(), "the DNS registration must stay live while both keys are live")
			o.Expect(registrations.Data[lifecycle.address]).NotTo(o.BeEmpty(), "the pool-address registration must be live simultaneously with the DNS key")
			// WMCO treats two records of one host as one host: the dual state is
			// a stable single bootstrap, and the Node must keep its identity
			// across a bounded window while both keys are live instead of being
			// torn down and re-bootstrapped per key.
			stabilityStart := time.Now()
			err = wait.PollUntilContextTimeout(ctx, 5*time.Second, 3*time.Minute, true, func(ctx context.Context) (bool, error) {
				node, getErr := oc.AdminKubeClient().CoreV1().Nodes().Get(ctx, baselineNodeName, metav1.GetOptions{})
				if getErr != nil {
					return false, fmt.Errorf("the dual registration must keep the Node alive: %w", getErr)
				}
				if node.UID != baselineNodeUID {
					return false, fmt.Errorf("the dual registration must keep the same Node: got UID %s, want %s", node.UID, baselineNodeUID)
				}
				if !suppliedNodeReady(node) {
					return false, fmt.Errorf("the dual registration must keep the Node Ready: node %s is not Ready", node.Name)
				}
				return time.Since(stabilityStart) >= 2*time.Minute, nil
			})
			o.Expect(err).NotTo(o.HaveOccurred(), "the dual registration was not a stable single-bootstrap state")

			g.By("Run a Windows workload on the single worker")
			namespace := "winc-42516"
			deploymentName := "win-webserver"
			defer winc.DeleteProject(oc, namespace)
			winc.CreateProject(oc, namespace)
			manifest := winc.GenerateWindowsWebServerYAML(winc.WindowsWebServerConfig{
				Name:         deploymentName,
				Namespace:    namespace,
				Image:        winc.WindowsDebugImage,
				Replicas:     1,
				NodeSelector: "kubernetes.io/hostname: " + lifecycle.node.Name,
			})
			o.Expect(winc.CreateResourceFromString(oc, namespace, manifest)).To(o.Succeed(), "failed to create the Windows workload")
			o.Expect(winc.WaitForDeploymentReady(oc, deploymentName, namespace, 5*time.Minute)).To(o.Succeed(), "the Windows workload did not become ready")
			pods, err := oc.AdminKubeClient().CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: "app=" + deploymentName})
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to list the Windows workload pods")
			placed, podIP := false, ""
			for i := range pods.Items {
				if pods.Items[i].Spec.NodeName == lifecycle.node.Name {
					placed, podIP = true, pods.Items[i].Status.PodIP
				}
			}
			o.Expect(placed).To(o.BeTrue(), "the Windows workload is not running on the dual-registered Node %s", lifecycle.node.Name)
			o.Expect(podIP).NotTo(o.BeEmpty(), "the Windows workload pod has no IP")
			// The page is polled until the listener serves it: readiness alone does
			// not prove the HTTP listener is up.
			page, err := waitForWorkloadPage(oc, podIP)
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to reach the Windows workload through the cluster network")
			o.Expect(page).To(o.ContainSubstring("Windows Container Web Server"), "the Windows workload did not serve its page")

			g.By("Remove the workload and withdraw the pool-address registration")
			// The workload must be gone before any withdrawal: the registration
			// writes run the workload guard, and the bound webserver pod would
			// refuse them on the spec's own success path.
			winc.DeleteProject(oc, namespace)
			o.Expect(lifecycle.withdrawRegistrationSilent(ctx, lifecycle.address)).To(o.Succeed(), "failed to withdraw the pool-address registration")
			// The Node must keep its identity across a bounded window, not a
			// single read: WMCO reacts to the windows-instances change
			// asynchronously, and one Get right after the write can still see
			// the old Node before an erroneous removal ever lands. Any
			// disappearance or replacement inside the window fails immediately.
			survivalStart := time.Now()
			err = wait.PollUntilContextTimeout(ctx, 5*time.Second, 3*time.Minute, true, func(ctx context.Context) (bool, error) {
				node, getErr := oc.AdminKubeClient().CoreV1().Nodes().Get(ctx, baselineNodeName, metav1.GetOptions{})
				if getErr != nil {
					return false, fmt.Errorf("the DNS registration must hold the Node while the pool key is withdrawn: %w", getErr)
				}
				if node.UID != baselineNodeUID {
					return false, fmt.Errorf("the surviving registration must keep the same Node: got UID %s, want %s", node.UID, baselineNodeUID)
				}
				if !suppliedNodeReady(node) {
					return false, fmt.Errorf("the DNS registration must keep the Node Ready while the pool key is withdrawn: node %s is not Ready", node.Name)
				}
				return time.Since(survivalStart) >= 2*time.Minute, nil
			})
			o.Expect(err).NotTo(o.HaveOccurred(), "the Node did not survive the pool-key withdrawal for the bounded window")

			g.By("Withdraw the DNS registration and release the reservation")
			o.Expect(lifecycle.deconfigureKey(ctx, dnsName)).To(o.Succeed(), "failed to withdraw the DNS registration")
			lifecycle.cleanupDeconfigured = true
			if err := waitBYOHDeconfigured(ctx, lifecycle); err != nil {
				// Reservation release is gated on proven cleanup: an unproven-clean
				// host must stay allocated for Terraform teardown instead.
				lifecycle.retainReservation = true
				o.Expect(err).NotTo(o.HaveOccurred(), "host cleanup was not proven after the dual-registration withdrawal")
			}
			o.Expect(lifecycle.cleanup(ctx)).To(o.Succeed(), "failed to release the reservation")
		})

	// OCP-91270 is the pool-lane successor to OCP-42484 (Configure Windows
	// instance with IP). It corrupts the version annotation to trigger WMCO's
	// reconciliation upgrade -- drain, reconfigure, uncordon -- and proves both
	// the node contract WMCO reconciles and a running workload survive the
	// cycle. The harmful `oc delete node` step from the legacy case is
	// deliberately omitted. Registration uses the pool address: the upgrade
	// machinery is registration-agnostic, and the DNS variants are owned by
	// OCP-42496/42516, which keeps this spec to one registration cycle. The
	// spec deadline equals the suite's 70-minute budget: the cycle carries a
	// 15-minute reconfiguration wait and a 10-minute workload re-verification
	// on top of the registration and cleanup waits.
	g.It("Author:rrasouli-OCP-91270 BYOH host reconfiguration via version annotation [BYOHPool][Serial][Disruptive]",
		g.SpecTimeout(70*time.Minute), g.FlakeAttempts(1), func(ctx g.SpecContext) {
			if !byohLifecycleOptIn(os.Getenv("TEST_SUITE")) {
				g.Skip("requires the dedicated provisioner-supplied BYOH job")
			}
			lifecycle, err := newSuppliedBYOHLifecycle(ctx, oc.AdminKubeClient().CoreV1())
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to initialize supplied BYOH lifecycle")
			e2e.Logf("BYOH reconfigure: test attempt started for host %s", lifecycle.address)
			g.DeferCleanup(func() {
				cleanupCtx, cancel := context.WithTimeout(context.Background(), 35*time.Minute)
				defer cancel()
				if !lifecycle.mutated {
					err := lifecycle.releaseUnmutatedClaim(cleanupCtx)
					e2e.Logf("BYOH reconfigure: deferred unmutated-claim handling finished for host %s: %v", lifecycle.address, err)
					o.Expect(err).To(o.Succeed(), "unmutated claim handling failed")
					return
				}
				err := lifecycle.cleanup(cleanupCtx)
				e2e.Logf("BYOH reconfigure: deferred cleanup finished for host %s: %v", lifecycle.address, err)
				o.Expect(err).To(o.Succeed(), "selected host remains reserved for Terraform teardown on failure")
			})

			g.By("Register the reserved host by its pool address")
			o.Expect(lifecycle.prepareForRegistration(ctx)).To(o.Succeed(), "failed to prepare the host for registration")
			o.Expect(lifecycle.register(ctx)).To(o.Succeed(), "failed to register the host")
			nodeUID := lifecycle.node.UID

			g.By("Run a Windows workload on the host")
			namespace := "winc-91270"
			deploymentName := "win-webserver"
			defer winc.DeleteProject(oc, namespace)
			winc.CreateProject(oc, namespace)
			manifest := winc.GenerateWindowsWebServerYAML(winc.WindowsWebServerConfig{
				Name:         deploymentName,
				Namespace:    namespace,
				Image:        winc.WindowsDebugImage,
				Replicas:     1,
				NodeSelector: "kubernetes.io/hostname: " + lifecycle.node.Name,
			})
			o.Expect(winc.CreateResourceFromString(oc, namespace, manifest)).To(o.Succeed(), "failed to create the Windows workload")
			podIP := winc.WorkloadPodIP(oc, ctx, namespace, deploymentName, lifecycle.node.Name)
			_, err = waitForWorkloadPage(oc, podIP)
			o.Expect(err).NotTo(o.HaveOccurred(), "the Windows workload did not serve its page before the reconfiguration")

			g.By("Trigger the reconciliation upgrade by corrupting the version annotation")
			workloadNode, err := oc.AdminKubeClient().CoreV1().Nodes().Get(ctx, lifecycle.node.Name, metav1.GetOptions{})
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to read the Node")
			workloadNode.Annotations[wmcoVersion] = "invalidVersion"
			_, err = oc.AdminKubeClient().CoreV1().Nodes().Update(ctx, workloadNode, metav1.UpdateOptions{})
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to corrupt the version annotation")

			g.By("Wait for WMCO to complete the drain, reconfigure and uncordon cycle")
			winc.WaitWMCOReconfigurationComplete(oc, lifecycle.node.Name, 15*time.Minute)

			g.By("Verify the node contract WMCO reconciled and that the workload survived")
			reconfigured, err := oc.AdminKubeClient().CoreV1().Nodes().Get(ctx, lifecycle.node.Name, metav1.GetOptions{})
			o.Expect(err).NotTo(o.HaveOccurred(), "failed to re-read the reconfigured Node")
			o.Expect(reconfigured.UID).To(o.Equal(nodeUID), "the Node object must survive the upgrade cycle")
			o.Expect(reconfigured.Labels).To(o.HaveKey(winc.WorkerRoleLabel), "the worker role label did not survive the upgrade cycle")
			o.Expect(reconfigured.Annotations).To(o.HaveKey("k8s.ovn.org/hybrid-overlay-node-subnet"),
				"the hybrid overlay subnet annotation did not survive the upgrade cycle")
			o.Expect(reconfigured.Annotations).To(o.HaveKey("k8s.ovn.org/hybrid-overlay-distributed-router-gateway-mac"),
				"the hybrid overlay MAC annotation did not survive the upgrade cycle")
			o.Expect(reconfigured.Annotations).To(o.HaveKey("windowsmachineconfig.openshift.io/pub-key-hash"),
				"the public key hash annotation did not survive the upgrade cycle")
			o.Expect(reconfigured.Annotations).To(o.HaveKey(usernameAnno),
				"the username annotation did not survive the upgrade cycle")
			o.Expect(reconfigured.Annotations[wmcoVersion]).To(o.Equal(reconfigured.Annotations[wmcoDesiredVersion]),
				"the version annotations did not converge")
			o.Expect(winc.WaitForDeploymentReady(oc, deploymentName, namespace, 10*time.Minute)).To(o.Succeed(),
				"the Windows workload did not survive the upgrade cycle")
			podIP = winc.WorkloadPodIP(oc, ctx, namespace, deploymentName, lifecycle.node.Name)
			_, err = waitForWorkloadPage(oc, podIP)
			o.Expect(err).NotTo(o.HaveOccurred(), "the Windows workload did not serve its page after the upgrade cycle")

			g.By("Release the reservation")
			winc.DeleteProject(oc, namespace)
			o.Expect(lifecycle.cleanup(ctx)).To(o.Succeed(), "failed to release the reservation")
		})
})

func byohLifecycleOptIn(suite string) bool {
	return suite == "windows-machine-config-operator/byoh-pool"
}
