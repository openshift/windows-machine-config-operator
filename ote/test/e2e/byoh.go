package winc

import (
	"context"
	"os"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"
	compat_otp "github.com/openshift/origin/test/extended/util/compat_otp"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	e2e "k8s.io/kubernetes/test/e2e/framework"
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
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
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
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()
			err := lifecycle.cleanup(cleanupCtx)
			e2e.Logf("BYOH key rotation: deferred host cleanup finished for host %s: %v", lifecycle.address, err)
			o.Expect(err).To(o.Succeed(), "selected host remains reserved for Terraform teardown on failure")
		})
		if lifecycle.node == nil {
			g.By("Register the deconfigured retry host")
			o.Expect(lifecycle.prepareForRegistration(ctx)).To(o.Succeed(), "failed to prepare the retry host")
			o.Expect(lifecycle.register(ctx)).To(o.Succeed(), "failed to register the retry host")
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
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
			defer cancel()
			// WMCO can only reach the host with the replacement key, so finish any pending
			// deconfiguration before restoring the original key and its annotations.
			if !lifecycle.cleanupDeconfigured {
				if err := lifecycle.deconfigure(cleanupCtx); err != nil {
					registered, regErr := lifecycle.registrationPresent(cleanupCtx)
					if regErr != nil {
						e2e.Logf("BYOH key rotation: could not read the registration after deconfiguration failure: %v", regErr)
					}
					if regErr == nil && registered {
						// The host was never withdrawn, so WMCO can still re-encrypt the
						// username annotations. Restore the original key before it is disposed.
						e2e.Logf("BYOH key rotation: deconfiguration failed before withdrawal; restoring the original key for host %s: %v", lifecycle.address, err)
						restoreErr := rotation.restore(cleanupCtx)
						e2e.Logf("BYOH key rotation: pre-withdrawal key restore finished: %v", restoreErr)
						o.Expect(restoreErr).To(o.Succeed(), "original private key must be restored while the registration is intact")
						return
					}
					e2e.Logf("BYOH key rotation: deferred deconfiguration failed; skipping key restore and retaining host %s: %v", lifecycle.address, err)
					return
				}
				lifecycle.cleanupDeconfigured = true
			}
			err := rotation.restore(cleanupCtx)
			e2e.Logf("BYOH key rotation: deferred key restore finished: %v", err)
			o.Expect(err).To(o.Succeed(), "original private key and BYOH annotations must be restored")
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
				if err := dyn.Resource(byohIDMSGVR).Delete(cleanupCtx, byohContainerdIDMSName, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
					e2e.Logf("BYOH containerd: failed to delete ImageDigestMirrorSet %s: %v", byohContainerdIDMSName, err)
				}
			})
			g.DeferCleanup(func() {
				if !lifecycle.mutated {
					return
				}
				cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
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
			o.Expect(waitBYOHContainerdPath(ctx, lifecycle, false)).To(o.Succeed(), "containerd directory must be absent after deconfiguration")

			g.By("Release the reservation")
			o.Expect(lifecycle.cleanup(ctx)).To(o.Succeed(), "failed to release the reservation")
		})
})

func byohLifecycleOptIn(suite string) bool {
	return suite == "windows-machine-config-operator/byoh-pool"
}
