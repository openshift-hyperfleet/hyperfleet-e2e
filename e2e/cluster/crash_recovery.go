package cluster

import (
	"context"
	"os"

	"github.com/openshift-hyperfleet/hyperfleet-e2e/pkg/config"

	"github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega" //nolint:staticcheck // dot import for test readability

	"github.com/openshift-hyperfleet/hyperfleet-e2e/pkg/client"
	"github.com/openshift-hyperfleet/hyperfleet-e2e/pkg/helper"
	"github.com/openshift-hyperfleet/hyperfleet-e2e/pkg/labels"
)

var _ = ginkgo.Describe("[Suite: cluster][negative] Cluster Can Reach Correct Status After Adapter Crash and Recovery",
	ginkgo.Serial, // Serial: kills and restarts adapter pod, disrupts concurrent specs
	ginkgo.Label(labels.Tier2, labels.Negative, labels.Adapter),
	func() {
		var (
			h                *helper.Helper
			adapterChartPath string
			apiChartPath     string
			baseDeployOpts   helper.AdapterDeploymentOptions
		)

		ginkgo.BeforeEach(func(ctx context.Context) {
			h = helper.New()

			// Clone adapter Helm chart
			ginkgo.By("Clone adapter Helm chart repository")
			var cleanupAdapterChart func() error
			var err error
			adapterChartPath, cleanupAdapterChart, err = h.CloneHelmChart(ctx, helper.HelmChartCloneOptions{
				Component: "adapter",
				RepoURL:   h.Cfg.AdapterDeployment.ChartRepo,
				Ref:       h.Cfg.AdapterDeployment.ChartRef,
				ChartPath: h.Cfg.AdapterDeployment.ChartPath,
				WorkDir:   helper.TestWorkDir,
			})
			Expect(err).NotTo(HaveOccurred(), "failed to clone adapter Helm chart")

			ginkgo.DeferCleanup(func(ctx context.Context) {
				ginkgo.By("Cleanup cloned adapter Helm chart")
				if cleanupErr := cleanupAdapterChart(); cleanupErr != nil {
					ginkgo.GinkgoWriter.Printf("Warning: failed to cleanup adapter chart: %v\n", cleanupErr)
				}
			})

			// Clone API Helm chart (needed to upgrade required adapters config)
			ginkgo.By("Clone API Helm chart repository")
			var cleanupAPIChart func() error
			apiChartPath, cleanupAPIChart, err = h.CloneHelmChart(ctx, helper.HelmChartCloneOptions{
				Component: "api",
				RepoURL:   h.Cfg.APIDeployment.ChartRepo,
				Ref:       h.Cfg.APIDeployment.ChartRef,
				ChartPath: h.Cfg.APIDeployment.ChartPath,
				WorkDir:   helper.TestWorkDir,
			})
			Expect(err).NotTo(HaveOccurred(), "failed to clone API Helm chart")

			ginkgo.DeferCleanup(func(ctx context.Context) {
				ginkgo.By("Cleanup cloned API Helm chart")
				if err := cleanupAPIChart(); err != nil {
					ginkgo.GinkgoWriter.Printf("Warning: failed to cleanup API chart: %v\n", err)
				}
			})

			baseDeployOpts = helper.AdapterDeploymentOptions{
				Namespace: h.Cfg.Namespace,
				ChartPath: adapterChartPath,
				Entity:    h.Entities.MustGet("Cluster"),
			}
		})

		ginkgo.It("should recover and report correct status after adapter crash",
			func(ctx context.Context) {
				adapterName := "cl-crash"

				err := os.Setenv("ADAPTER_NAME", adapterName)
				Expect(err).NotTo(HaveOccurred(), "failed to set ADAPTER_NAME environment variable")
				ginkgo.DeferCleanup(func() {
					_ = os.Unsetenv("ADAPTER_NAME")
				})

				releaseName := helper.GenerateAdapterReleaseName(h.Entities.MustGet("Cluster"), adapterName)

				// Step 1a: Deploy dedicated crash-adapter
				ginkgo.By("Deploy dedicated crash-adapter")
				deployOpts := baseDeployOpts
				deployOpts.ReleaseName = releaseName
				deployOpts.AdapterName = adapterName

				err = h.DeployAdapter(ctx, deployOpts)
				// Register adapter cleanup (executed AFTER API config restore due to LIFO)
				ginkgo.DeferCleanup(func(ctx context.Context) {
					ginkgo.By("Uninstall crash-adapter")
					if uninstallErr := h.UninstallAdapter(ctx, releaseName, h.Cfg.Namespace); uninstallErr != nil {
						ginkgo.GinkgoWriter.Printf(
							"Warning: failed to uninstall adapter %s: %v\n",
							releaseName,
							uninstallErr,
						)
					}

					if h.Cfg.BrokerType == config.BrokerTypeGooglePubSub {
						ginkgo.By("Clean up Pub/Sub subscription and dlq topic for adapter")
						if deleteErr := h.DeletePubSubResourcesForAdapter(ctx, deployOpts.Entity, adapterName); deleteErr != nil {
							ginkgo.GinkgoWriter.Printf(
								"Warning: failed to delete Pub/Sub subscription and dlq topic for adapter %s: %v\n",
								adapterName,
								deleteErr,
							)
						}
					}
				})
				Expect(err).NotTo(HaveOccurred(), "failed to deploy crash-adapter")
				ginkgo.GinkgoWriter.Printf("Deployed crash-adapter: release=%s\n", releaseName)

				// Step 1b: Upgrade API to add crash-adapter to required adapters
				ginkgo.By("Upgrade API to add crash-adapter to required adapters")
				originalAdapters := h.GetAPIRequiredAdapters(h.Entities.MustGet("Cluster"))
				updatedAdapters := append(append([]string{}, originalAdapters...), adapterName)

				// Register API config restore AFTER adapter cleanup registration (LIFO → executes FIRST)
				ginkgo.DeferCleanup(func(ctx context.Context) {
					ginkgo.By("Restore API required adapters to original config")
					restoreErr := h.RestoreAPIRequiredAdaptersWithRetry(
						ctx, h.Entities.MustGet("Cluster"), apiChartPath, h.Cfg.Namespace, originalAdapters, 3,
					)
					if restoreErr != nil {
						ginkgo.GinkgoWriter.Printf("CRITICAL: %v\n", restoreErr)
					}
				})

				err = h.UpgradeAPIRequiredAdapters(
					ctx,
					h.Entities.MustGet("Cluster"),
					apiChartPath,
					h.Cfg.Namespace,
					updatedAdapters,
				)
				Expect(err).NotTo(HaveOccurred(), "failed to upgrade API with crash-adapter in required adapters")

				// Step 1c: Find deployment name and scale down to simulate crash
				deploymentName, err := h.GetDeploymentName(ctx, h.Cfg.Namespace, releaseName)
				Expect(err).NotTo(HaveOccurred(), "failed to find crash-adapter deployment name")

				ginkgo.By("Scale down crash-adapter to simulate crash")
				err = h.ScaleDeployment(ctx, h.Cfg.Namespace, deploymentName, 0)
				Expect(err).NotTo(HaveOccurred(), "failed to scale down crash-adapter")

				// Step 2: Create cluster while crash-adapter is down
				ginkgo.By("Submit an API request to create a Cluster resource")
				cluster, err := h.Client.CreateClusterFromPayload(
					ctx,
					h.TestDataPath("payloads/clusters/cluster-request.json"),
				)
				Expect(err).NotTo(HaveOccurred(), "failed to create cluster")
				Expect(cluster.ID).NotTo(BeNil(), "cluster ID should be generated")
				clusterID := *cluster.ID
				ginkgo.GinkgoWriter.Printf("Created cluster ID: %s, Name: %s\n", clusterID, cluster.Name)

				ginkgo.DeferCleanup(func(ctx context.Context) {
					ginkgo.By("Cleanup test cluster " + clusterID)
					if cleanupErr := h.CleanupTestResource(ctx, h.Entities.MustGet("Cluster"), "", clusterID); cleanupErr != nil {
						ginkgo.GinkgoWriter.Printf("Warning: failed to cleanup cluster %s: %v\n", clusterID, cleanupErr)
					}
				})

				// Step 3: Verify crash-adapter has not reported status and cluster is not Reconciled
				ginkgo.By("Verify crash-adapter has not reported status")
				verifyAdapterAbsent(ctx, h, clusterID, adapterName)

				ginkgo.By("Verify cluster Reconciled=False due to missing crash-adapter")
				verifyClusterNotReconciled(ctx, h, clusterID)

				ginkgo.GinkgoWriter.Printf("Verified: crash-adapter absent, cluster Reconciled=False\n")

				// Step 4: Restore crash-adapter and verify recovery
				ginkgo.By("Restore crash-adapter by scaling up")
				err = h.ScaleDeployment(ctx, h.Cfg.Namespace, deploymentName, 1)
				Expect(err).NotTo(HaveOccurred(), "failed to scale up crash-adapter")

				ginkgo.By("Verify crash-adapter reports correct status after recovery")
				verifyAdapterRecovery(ctx, h, clusterID, adapterName)

				ginkgo.By("Verify cluster reaches Reconciled=True after crash-adapter recovery")
				verifyClusterReconciled(ctx, h, clusterID)

				ginkgo.GinkgoWriter.Printf("Verified: crash-adapter recovered, cluster Reconciled=True\n")
			})
	},
)

// verifyAdapterAbsent verifies the specified adapter has not reported status while other adapters have.
func verifyAdapterAbsent(ctx context.Context, h *helper.Helper, clusterID, adapterName string) {
	Eventually(func(g Gomega) {
		statuses, err := h.Client.GetClusterStatuses(ctx, clusterID)
		g.Expect(err).NotTo(HaveOccurred(), "failed to get cluster statuses")

		for _, status := range statuses.Items {
			g.Expect(status.Adapter).NotTo(Equal(adapterName),
				"crash-adapter should NOT be present in statuses (it is unavailable)")
		}

		// At least one other adapter should have reported
		g.Expect(len(statuses.Items)).To(BeNumerically(">", 0),
			"other adapters should have reported their statuses")
	}, h.Cfg.Timeouts.Adapter.Processing, h.Cfg.Polling.Interval).Should(Succeed())
}

// verifyClusterNotReconciled verifies the cluster Reconciled condition remains False.
func verifyClusterNotReconciled(ctx context.Context, h *helper.Helper, clusterID string) {
	// Two sentinel re-send cycles: one may already be underway when the check starts.
	Consistently(func(g Gomega) {
		cl, err := h.Client.GetCluster(ctx, clusterID)
		g.Expect(err).NotTo(HaveOccurred(), "failed to get cluster")
		g.Expect(cl.Status).NotTo(BeNil(), "cluster status should be present")

		g.Expect(h.HasResourceCondition(cl.Status.Conditions,
			client.ConditionTypeReconciled, client.ResourceConditionStatusFalse)).To(BeTrue(),
			"cluster Reconciled condition should remain False while crash-adapter is unavailable")
	}, 2*h.Cfg.Sentinel.ResendCycle(), h.Cfg.Polling.Interval).Should(Succeed())
}

// verifyAdapterRecovery verifies the specified adapter has recovered with correct conditions.
func verifyAdapterRecovery(ctx context.Context, h *helper.Helper, clusterID, adapterName string) {
	Eventually(func(g Gomega) {
		statuses, err := h.Client.GetClusterStatuses(ctx, clusterID)
		g.Expect(err).NotTo(HaveOccurred(), "failed to get cluster statuses")

		var adapterStatus *client.AdapterStatus
		for i, status := range statuses.Items {
			if status.Adapter == adapterName {
				adapterStatus = &statuses.Items[i]
				break
			}
		}
		g.Expect(adapterStatus).NotTo(BeNil(),
			"crash-adapter should be present in statuses after recovery")

		g.Expect(h.HasAdapterCondition(adapterStatus.Conditions,
			client.ConditionTypeApplied, client.AdapterConditionStatusTrue)).To(BeTrue(),
			"crash-adapter should have Applied=True after recovery")

		g.Expect(h.HasAdapterCondition(adapterStatus.Conditions,
			client.ConditionTypeAvailable, client.AdapterConditionStatusTrue)).To(BeTrue(),
			"crash-adapter should have Available=True after recovery")

		g.Expect(h.HasAdapterCondition(adapterStatus.Conditions,
			client.ConditionTypeHealth, client.AdapterConditionStatusTrue)).To(BeTrue(),
			"crash-adapter should have Health=True after recovery")

		g.Expect(adapterStatus.ObservedGeneration).To(Equal(int32(1)),
			"observed_generation should be 1")
	}, h.Cfg.Timeouts.Adapter.Processing, h.Cfg.Polling.Interval).Should(Succeed())
}

// verifyClusterReconciled verifies the cluster reaches Reconciled=True and Available=True.
func verifyClusterReconciled(ctx context.Context, h *helper.Helper, clusterID string) {
	Eventually(func(g Gomega) {
		cl, err := h.Client.GetCluster(ctx, clusterID)
		g.Expect(err).NotTo(HaveOccurred(), "failed to get cluster")
		g.Expect(cl.Status).NotTo(BeNil(), "cluster status should be present")

		g.Expect(h.HasResourceCondition(cl.Status.Conditions,
			client.ConditionTypeReconciled, client.ResourceConditionStatusTrue)).To(BeTrue(),
			"cluster Reconciled condition should transition to True")

		g.Expect(h.HasResourceCondition(cl.Status.Conditions,
			client.ConditionTypeLastKnownReconciled, client.ResourceConditionStatusTrue)).To(BeTrue(),
			"cluster LastKnownReconciled condition should transition to True")
	}, h.Entities.MustGet("Cluster").Timeouts.Reconciled, h.Cfg.Polling.Interval).Should(Succeed())
}
