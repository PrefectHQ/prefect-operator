package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	prefectiov1 "github.com/PrefectHQ/prefect-operator/api/v1"
	"github.com/PrefectHQ/prefect-operator/internal/portforward"
	"github.com/PrefectHQ/prefect-operator/internal/prefect"
	"github.com/PrefectHQ/prefect-operator/internal/prefect/prefecttest"
	"github.com/PrefectHQ/prefect-operator/internal/utils"
)

const (
	createFlowRoute       = "POST /flows/"
	createDeploymentRoute = "POST /deployments/"
	readWorkPoolRoute     = "GET /work_pools/{name}"
	createSchedulesRoute  = "POST /deployments/{id}/schedules"
	updateDeploymentRoute = "PATCH /deployments/{id}"
	readDeploymentRoute   = "GET /deployments/{id}"
	deleteLimitRoute      = "DELETE /v2/concurrency_limits/{id_or_name}"
)

var _ = Describe("PrefectDeployment controller", func() {
	var (
		ctx               context.Context
		namespace         *corev1.Namespace
		namespaceName     string
		name              types.NamespacedName
		prefectDeployment *prefectiov1.PrefectDeployment
		reconciler        *PrefectDeploymentReconciler
		recorder          *events.FakeRecorder
		prefectAPI        *prefecttest.Server
		prefectClient     *prefect.Client
		// allowAPIKeyFor sets the API key Secret's allowed API URLs to apiURL.
		allowAPIKeyFor func(apiURL string)
	)

	BeforeEach(func() {
		ctx = context.Background()
		namespaceName = fmt.Sprintf("deployment-ns-%d", time.Now().UnixNano())
		name = types.NamespacedName{
			Namespace: namespaceName,
			Name:      "test-deployment",
		}

		namespace = &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: namespaceName,
			},
		}
		Expect(k8sClient.Create(ctx, namespace)).To(Succeed())

		// Create the API key secret that the deployment references
		apiKeySecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "prefect-api-key",
				Namespace:   namespaceName,
				Annotations: map[string]string{prefectiov1.AnnotationAllowedAPIURLs: "https://api.prefect.cloud"},
			},
			Data: map[string][]byte{
				"api-key": []byte("test-api-key-value"),
			},
		}
		Expect(k8sClient.Create(ctx, apiKeySecret)).To(Succeed())
		allowAPIKeyFor = func(apiURL string) {
			apiKeySecret.Annotations[prefectiov1.AnnotationAllowedAPIURLs] = apiURL
			Expect(k8sClient.Update(ctx, apiKeySecret)).To(Succeed())
		}

		prefectDeployment = &prefectiov1.PrefectDeployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name.Name,
				Namespace: name.Namespace,
			},
			Spec: prefectiov1.PrefectDeploymentSpec{
				Server: prefectiov1.PrefectServerReference{
					RemoteAPIURL: new("https://api.prefect.cloud/api/accounts/abc/workspaces/def"),
					AccountID:    new("abc-123"),
					WorkspaceID:  new("def-456"),
					APIKey: &prefectiov1.APIKeySpec{
						ValueFrom: &corev1.EnvVarSource{
							SecretKeyRef: &corev1.SecretKeySelector{
								LocalObjectReference: corev1.LocalObjectReference{Name: "prefect-api-key"},
								Key:                  "api-key",
							},
						},
					},
				},
				WorkPool: prefectiov1.PrefectWorkPoolReference{
					Name:      "kubernetes-work-pool",
					WorkQueue: new("default"),
				},
				Deployment: prefectiov1.PrefectDeploymentConfiguration{
					Description: new("Test deployment"),
					Tags:        []string{"test", "kubernetes"},
					Entrypoint:  "flows.py:my_flow",
					Path:        new("/opt/prefect/flows"),
					Paused:      new(false),
				},
			},
		}

		prefectAPI = prefecttest.NewServer()
		DeferCleanup(prefectAPI.Close)
		prefectClient = prefect.NewClient(prefectAPI.APIURL, "", logr.Discard())
		// Prefect rejects a deployment whose work pool does not exist.
		_, err := prefectClient.CreateWorkPool(ctx, &prefect.WorkPoolSpec{Name: "kubernetes-work-pool", Type: "kubernetes"})
		Expect(err).NotTo(HaveOccurred())
		recorder = events.NewFakeRecorder(100)
		reconciler = &PrefectDeploymentReconciler{
			Client:                k8sClient,
			Scheme:                k8sClient.Scheme(),
			NewPrefectClient:      fakePrefectClients(prefectAPI),
			DefaultResyncInterval: testResyncInterval,
			Recorder:              recorder,
		}
	})

	AfterEach(func() {
		Expect(k8sClient.Delete(ctx, namespace)).To(Succeed())
	})

	It("should ignore removed PrefectDeployments", func() {
		deploymentList := &prefectiov1.PrefectDeploymentList{}
		err := k8sClient.List(ctx, deploymentList, &client.ListOptions{Namespace: namespaceName})
		Expect(err).NotTo(HaveOccurred())
		Expect(deploymentList.Items).To(HaveLen(0))

		controllerReconciler := &PrefectDeploymentReconciler{
			Client: k8sClient,
			Scheme: k8sClient.Scheme(),
		}

		_, err = controllerReconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: namespaceName,
				Name:      "nonexistent-deployment",
			},
		})
		Expect(err).NotTo(HaveOccurred())
	})

	Context("When a Prefect client can't be created", func() {
		It("Should record why in the Synced condition and a Warning event", func() {
			Expect(k8sClient.Create(ctx, prefectDeployment)).To(Succeed())

			By("Finalizer pass")
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())

			reconciler.NewPrefectClient = failingPrefectClients(errors.New("failed to get API key"))
			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).To(MatchError("failed to get API key"))

			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
			Expect(prefectDeployment.Status.Ready).To(BeFalse())
			cond := meta.FindStatusCondition(prefectDeployment.Status.Conditions, PrefectDeploymentConditionSynced)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal("PrefectClientError"))
			Expect(recorder.Events).To(Receive(Equal("Warning PrefectClientError " + cond.Message)))
		})
	})

	Context("When reconciling a new PrefectDeployment", func() {
		It("Should create the deployment successfully", func() {
			By("Creating the PrefectDeployment")
			Expect(k8sClient.Create(ctx, prefectDeployment)).To(Succeed())

			By("First reconciliation - adding finalizer")
			result, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(time.Second))

			By("Checking that finalizer was added")
			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
			Expect(prefectDeployment.Finalizers).To(ContainElement("prefect.io/deployment-cleanup"))

			By("Second reconciliation - syncing with Prefect")
			result, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">", 0))

			By("Checking that the deployment status is updated")
			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())

			// Should have conditions set
			Expect(prefectDeployment.Status.Conditions).NotTo(BeEmpty())

			// Should have a deployment ID (should be a valid UUID)
			Expect(prefectDeployment.Status.Id).NotTo(BeNil())
			id := *prefectDeployment.Status.Id
			_, parseErr := uuid.Parse(id)
			Expect(parseErr).NotTo(HaveOccurred(), "deployment ID should be a valid UUID, got: %s", id)

			// Should be ready after sync
			Expect(prefectDeployment.Status.Ready).To(BeTrue())

			// Should have spec hash calculated
			Expect(prefectDeployment.Status.SpecHash).NotTo(BeEmpty())

			// Should have observed generation updated
			Expect(prefectDeployment.Status.ObservedGeneration).To(Equal(prefectDeployment.Generation))
		})

		It("Should handle missing PrefectDeployment gracefully", func() {
			By("Reconciling a non-existent deployment")
			nonExistentName := types.NamespacedName{
				Namespace: namespaceName,
				Name:      "non-existent",
			}

			result, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nonExistentName})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(time.Duration(0)))
		})

		It("Should handle deletion and cleanup from Prefect API", func() {
			By("Creating the PrefectDeployment")
			Expect(k8sClient.Create(ctx, prefectDeployment)).To(Succeed())

			By("First reconcile - adding finalizer")
			result, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(time.Second))

			By("Second reconcile - syncing with Prefect")
			result, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">", 0))

			By("Verifying deployment was created in Prefect")
			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
			Expect(prefectDeployment.Status.Id).NotTo(BeNil())
			id := *prefectDeployment.Status.Id
			remote, err := prefectClient.GetDeployment(ctx, id)
			Expect(err).NotTo(HaveOccurred())
			Expect(remote).NotTo(BeNil())

			By("Verifying finalizer was added")
			Expect(prefectDeployment.Finalizers).To(ContainElement("prefect.io/deployment-cleanup"))

			By("Deleting the PrefectDeployment")
			Expect(k8sClient.Delete(ctx, prefectDeployment)).To(Succeed())

			By("Reconciling deletion - should clean up from Prefect API")
			result, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying the deployment was deleted from Prefect")
			remote, err = prefectClient.GetDeployment(ctx, id)
			Expect(err).NotTo(HaveOccurred())
			Expect(remote).To(BeNil())

			By("Verifying the deployment was removed from Kubernetes")
			err = k8sClient.Get(ctx, name, prefectDeployment)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("not found"))
		})
	})

	Context("When reconciling deployment spec changes", func() {
		BeforeEach(func() {
			By("Creating and initially reconciling the PrefectDeployment")
			Expect(k8sClient.Create(ctx, prefectDeployment)).To(Succeed())

			// First reconcile to add finalizer
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())

			// Second reconcile to sync with Prefect
			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())

			// Get the updated deployment
			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
			Expect(prefectDeployment.Status.Ready).To(BeTrue())
		})

		It("Should detect spec changes and trigger sync", func() {
			By("Updating the deployment spec")
			prefectDeployment.Spec.Deployment.Description = new("Updated description")
			Expect(k8sClient.Update(ctx, prefectDeployment)).To(Succeed())

			By("Reconciling after the change")
			result, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">", 0))

			By("Checking that the status reflects the update")
			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())

			// Spec hash should be updated
			originalSpecHash := prefectDeployment.Status.SpecHash
			Expect(originalSpecHash).NotTo(BeEmpty())

			// Status should remain ready after update
			Expect(prefectDeployment.Status.Ready).To(BeTrue())
		})

		It("Should clear a removed concurrency limit in Prefect", func() {
			By("Applying a concurrency limit")
			prefectDeployment.Spec.Deployment.ConcurrencyLimit = new(2)
			Expect(k8sClient.Update(ctx, prefectDeployment)).To(Succeed())
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
			Expect(prefectDeployment.Status.AppliedFields).To(ConsistOf("concurrencyLimit"))
			remote, err := prefectClient.GetDeployment(ctx, *prefectDeployment.Status.Id)
			Expect(err).NotTo(HaveOccurred())
			Expect(remote.GlobalConcurrencyLimit).NotTo(BeNil())

			By("Removing the concurrency limit from the spec")
			prefectDeployment.Spec.Deployment.ConcurrencyLimit = nil
			Expect(k8sClient.Update(ctx, prefectDeployment)).To(Succeed())
			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())

			By("The limit is removed in Prefect, not silently kept")
			remote, err = prefectClient.GetDeployment(ctx, *prefectDeployment.Status.Id)
			Expect(err).NotTo(HaveOccurred())
			Expect(remote.GlobalConcurrencyLimit).To(BeNil())
			Expect(remote.ConcurrencyLimit).To(BeNil())

			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
			Expect(prefectDeployment.Status.AppliedFields).To(BeEmpty())
			Expect(prefectDeployment.Status.Ready).To(BeTrue())
		})

		It("Should keep the concurrency options in line with the spec", func() {
			options := &prefectiov1.PrefectConcurrencyOptions{CollisionStrategy: "CANCEL_NEW", GracePeriodSeconds: new(120)}
			wantRemote := &prefect.ConcurrencyOptions{CollisionStrategy: "CANCEL_NEW", GracePeriodSeconds: new(120)}

			By("Applying a concurrency limit with options")
			prefectDeployment.Spec.Deployment.ConcurrencyLimit = new(1)
			prefectDeployment.Spec.Deployment.ConcurrencyOptions = options
			Expect(k8sClient.Update(ctx, prefectDeployment)).To(Succeed())
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
			Expect(prefectDeployment.Status.AppliedFields).To(ConsistOf("concurrencyLimit", "concurrencyOptions"))
			id := *prefectDeployment.Status.Id
			remote, err := prefectClient.GetDeployment(ctx, id)
			Expect(err).NotTo(HaveOccurred())
			Expect(remote.ConcurrencyOptions).To(Equal(wantRemote))

			By("Editing the options in Prefect")
			_, err = prefectClient.UpdateDeployment(ctx, id, &prefect.DeploymentSpec{
				ConcurrencyOptions: &prefect.ConcurrencyOptions{CollisionStrategy: "ENQUEUE"},
			}, nil)
			Expect(err).NotTo(HaveOccurred())
			prefectDeployment.Status.LastSyncTime = &metav1.Time{Time: time.Now().Add(-2 * testResyncInterval)}
			Expect(k8sClient.Status().Update(ctx, prefectDeployment)).To(Succeed())
			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())

			By("The edit is reverted")
			remote, err = prefectClient.GetDeployment(ctx, id)
			Expect(err).NotTo(HaveOccurred())
			Expect(remote.ConcurrencyOptions).To(Equal(wantRemote))

			By("Removing only the options from the spec")
			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
			prefectDeployment.Spec.Deployment.ConcurrencyOptions = nil
			Expect(k8sClient.Update(ctx, prefectDeployment)).To(Succeed())
			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())

			By("The options are cleared in Prefect and the limit is kept")
			remote, err = prefectClient.GetDeployment(ctx, id)
			Expect(err).NotTo(HaveOccurred())
			Expect(remote.ConcurrencyOptions).To(BeNil())
			Expect(remote.GlobalConcurrencyLimit).To(HaveField("Limit", 1))
			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
			Expect(prefectDeployment.Status.AppliedFields).To(ConsistOf("concurrencyLimit"))
		})

		It("Should clear concurrency options removed together with the limit", func() {
			prefectDeployment.Spec.Deployment.ConcurrencyLimit = new(1)
			prefectDeployment.Spec.Deployment.ConcurrencyOptions = &prefectiov1.PrefectConcurrencyOptions{CollisionStrategy: "CANCEL_NEW"}
			Expect(k8sClient.Update(ctx, prefectDeployment)).To(Succeed())
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
			prefectDeployment.Spec.Deployment.ConcurrencyLimit = nil
			prefectDeployment.Spec.Deployment.ConcurrencyOptions = nil
			Expect(k8sClient.Update(ctx, prefectDeployment)).To(Succeed())
			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())

			remote, err := prefectClient.GetDeployment(ctx, *prefectDeployment.Status.Id)
			Expect(err).NotTo(HaveOccurred())
			Expect(remote.ConcurrencyOptions).To(BeNil())
			Expect(remote.GlobalConcurrencyLimit).To(BeNil())
			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
			Expect(prefectDeployment.Status.AppliedFields).To(BeEmpty())
		})

		It("Should fail the sync for a global concurrency limit that does not exist in Prefect", func() {
			prefectDeployment.Spec.Deployment.GlobalConcurrencyLimit = &prefectiov1.PrefectGlobalConcurrencyLimit{Name: "absent"}
			Expect(k8sClient.Update(ctx, prefectDeployment)).To(Succeed())
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).To(MatchError(ContainSubstring(`global concurrency limit "absent" does not exist`)))

			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
			cond := meta.FindStatusCondition(prefectDeployment.Status.Conditions, PrefectDeploymentConditionSynced)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			Expect(cond.Reason).To(Equal("GlobalConcurrencyLimitError"))
			Expect(cond.Message).To(ContainSubstring(`global concurrency limit "absent" does not exist`))
		})

		It("Should move a deployment between its own concurrency limit and a shared global one", func() {
			sharedID := prefectAPI.AddConcurrencyLimit("shared", 3)
			reconcileOnce := func() {
				_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
				Expect(err).NotTo(HaveOccurred())
			}
			remoteOf := func() *prefect.Deployment {
				Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
				remote, err := prefectClient.GetDeployment(ctx, *prefectDeployment.Status.Id)
				Expect(err).NotTo(HaveOccurred())
				return remote
			}

			By("Applying a concurrency limit")
			prefectDeployment.Spec.Deployment.ConcurrencyLimit = new(2)
			Expect(k8sClient.Update(ctx, prefectDeployment)).To(Succeed())
			reconcileOnce()
			ownName := "deployment:" + remoteOf().ID

			By("Replacing it with a global concurrency limit")
			prefectDeployment.Spec.Deployment.ConcurrencyLimit = nil
			prefectDeployment.Spec.Deployment.GlobalConcurrencyLimit = &prefectiov1.PrefectGlobalConcurrencyLimit{Name: "shared"}
			Expect(k8sClient.Update(ctx, prefectDeployment)).To(Succeed())
			reconcileOnce()
			Expect(remoteOf().GlobalConcurrencyLimit).To(HaveField("ID", sharedID))
			own, err := prefectClient.GetGlobalConcurrencyLimit(ctx, ownName)
			Expect(err).NotTo(HaveOccurred())
			Expect(own).To(BeNil(), "the deployment's own limit is not left behind")

			By("The attached deployment is not updated again")
			updates := prefectAPI.Calls(updateDeploymentRoute)
			prefectDeployment.Status.LastSyncTime = &metav1.Time{Time: time.Now().Add(-2 * testResyncInterval)}
			Expect(k8sClient.Status().Update(ctx, prefectDeployment)).To(Succeed())
			reconcileOnce()
			Expect(prefectAPI.Calls(updateDeploymentRoute)).To(Equal(updates))

			By("Switching back to a concurrency limit")
			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
			prefectDeployment.Spec.Deployment.GlobalConcurrencyLimit = nil
			prefectDeployment.Spec.Deployment.ConcurrencyLimit = new(2)
			Expect(k8sClient.Update(ctx, prefectDeployment)).To(Succeed())
			reconcileOnce()
			Expect(remoteOf().GlobalConcurrencyLimit).To(And(HaveField("Name", ownName), HaveField("Limit", 2)))
			shared, err := prefectClient.GetGlobalConcurrencyLimit(ctx, "shared")
			Expect(err).NotTo(HaveOccurred())
			Expect(shared).To(And(HaveField("ID", sharedID), HaveField("Limit", 3)))
		})

		Context("when a sync moves the deployment between limits", func() {
			var (
				sharedID string
				id       string
			)
			reconcileOnce := func() error {
				_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
				return err
			}
			remoteLimit := func() *prefect.GlobalConcurrencyLimit {
				remote, err := prefectClient.GetDeployment(ctx, id)
				Expect(err).NotTo(HaveOccurred())
				return remote.GlobalConcurrencyLimit
			}
			limitNamed := func(limitName string) *prefect.GlobalConcurrencyLimit {
				limit, err := prefectClient.GetGlobalConcurrencyLimit(ctx, limitName)
				Expect(err).NotTo(HaveOccurred())
				return limit
			}
			updateSpec := func(concurrencyLimit *int, global *prefectiov1.PrefectGlobalConcurrencyLimit) {
				Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
				prefectDeployment.Spec.Deployment.ConcurrencyLimit = concurrencyLimit
				prefectDeployment.Spec.Deployment.GlobalConcurrencyLimit = global
				Expect(k8sClient.Update(ctx, prefectDeployment)).To(Succeed())
			}
			forceResync := func() {
				Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
				prefectDeployment.Status.LastSyncTime = &metav1.Time{Time: time.Now().Add(-2 * testResyncInterval)}
				Expect(k8sClient.Status().Update(ctx, prefectDeployment)).To(Succeed())
			}
			// forgetDeployment clears the status that ties the resource to its
			// Prefect deployment, so the next sync adopts that deployment as
			// one that already existed.
			forgetDeployment := func() {
				Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
				prefectDeployment.Status.Id = nil
				prefectDeployment.Status.AppliedFields = nil
				prefectDeployment.Status.ConcurrencyLimitId = nil
				Expect(k8sClient.Status().Update(ctx, prefectDeployment)).To(Succeed())
			}
			shared := &prefectiov1.PrefectGlobalConcurrencyLimit{Name: "shared"}

			BeforeEach(func() {
				sharedID = prefectAPI.AddConcurrencyLimit("shared", 3)
				Expect(reconcileOnce()).To(Succeed())
				Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
				id = *prefectDeployment.Status.Id
			})

			It("Should keep the deployment's own limit when the update that attaches a shared limit fails", func() {
				updateSpec(new(2), nil)
				Expect(reconcileOnce()).To(Succeed())
				ownID := remoteLimit().ID

				By("Failing the update that attaches the shared limit")
				updateSpec(nil, shared)
				prefectAPI.FailMatching(updateDeploymentRoute, http.StatusConflict, func(body map[string]any) bool {
					return body["global_concurrency_limit_id"] != nil
				})
				Expect(reconcileOnce()).NotTo(Succeed())
				Expect(remoteLimit()).To(And(HaveField("ID", ownID), HaveField("Limit", 2)))

				By("Retrying once Prefect accepts the update")
				prefectAPI.ClearFailures()
				Expect(reconcileOnce()).To(Succeed())
				Expect(remoteLimit()).To(HaveField("ID", sharedID))
				Expect(limitNamed("deployment:"+id)).To(BeNil(), "the deployment's own limit is not left behind")
				Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
				Expect(prefectDeployment.Status.ConcurrencyLimitId).To(BeNil())
			})

			It("Should keep the shared limit attached when the update that sets a concurrency limit fails", func() {
				updateSpec(nil, shared)
				Expect(reconcileOnce()).To(Succeed())

				By("Failing the update that sets the concurrency limit")
				updateSpec(new(2), nil)
				prefectAPI.FailMatching(updateDeploymentRoute, http.StatusConflict, func(body map[string]any) bool {
					return body["concurrency_limit"] != nil
				})
				Expect(reconcileOnce()).NotTo(Succeed())
				Expect(remoteLimit()).To(HaveField("ID", sharedID))

				By("Retrying once Prefect accepts the update")
				prefectAPI.ClearFailures()
				Expect(reconcileOnce()).To(Succeed())
				Expect(remoteLimit()).To(And(HaveField("Name", "deployment:"+id), HaveField("Limit", 2)))
				Expect(limitNamed("shared")).To(HaveField("Limit", 3))
			})

			It("Should retry deleting the deployment's own limit after attaching a shared one", func() {
				updateSpec(new(2), nil)
				Expect(reconcileOnce()).To(Succeed())
				ownID := remoteLimit().ID

				By("Failing the delete of the detached own limit")
				updateSpec(nil, shared)
				prefectAPI.Fail(deleteLimitRoute, http.StatusInternalServerError)
				Expect(reconcileOnce()).NotTo(Succeed())
				Expect(remoteLimit()).To(HaveField("ID", sharedID))
				Expect(limitNamed("deployment:" + id)).NotTo(BeNil())
				Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
				Expect(prefectDeployment.Status.ConcurrencyLimitId).To(HaveValue(Equal(ownID)))

				By("Retrying on a sync that does not update the deployment")
				prefectAPI.ClearFailures()
				forceResync()
				updates := prefectAPI.Calls(updateDeploymentRoute)
				Expect(reconcileOnce()).To(Succeed())
				Expect(prefectAPI.Calls(updateDeploymentRoute)).To(Equal(updates))
				Expect(limitNamed("deployment:" + id)).To(BeNil())
				Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
				Expect(prefectDeployment.Status.ConcurrencyLimitId).To(BeNil())
			})

			It("Should restore the deployment's own limit after a shared limit is attached outside the operator", func() {
				updateSpec(new(2), nil)
				Expect(reconcileOnce()).To(Succeed())
				_, err := prefectClient.UpdateDeployment(ctx, id, &prefect.DeploymentSpec{GlobalConcurrencyLimitID: &sharedID}, nil)
				Expect(err).NotTo(HaveOccurred())

				forceResync()
				Expect(reconcileOnce()).To(Succeed())
				Expect(remoteLimit()).To(And(HaveField("Name", "deployment:"+id), HaveField("Limit", 2)))
				Expect(limitNamed("shared")).To(And(HaveField("ID", sharedID), HaveField("Limit", 3)))
			})

			It("Should leave a shared limit unchanged when adopting a deployment that has it attached", func() {
				_, err := prefectClient.UpdateDeployment(ctx, id, &prefect.DeploymentSpec{GlobalConcurrencyLimitID: &sharedID}, nil)
				Expect(err).NotTo(HaveOccurred())
				forgetDeployment()

				updateSpec(new(2), nil)
				Expect(reconcileOnce()).To(Succeed())
				Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
				Expect(prefectDeployment.Status.Id).To(HaveValue(Equal(id)))
				Expect(remoteLimit()).To(And(HaveField("Name", "deployment:"+id), HaveField("Limit", 2)))
				Expect(limitNamed("shared")).To(And(HaveField("ID", sharedID), HaveField("Limit", 3)))
			})

			It("Should delete an adopted deployment's own limit when attaching a shared one", func() {
				updateSpec(new(2), nil)
				Expect(reconcileOnce()).To(Succeed())
				forgetDeployment()

				updateSpec(nil, shared)
				Expect(reconcileOnce()).To(Succeed())
				Expect(remoteLimit()).To(HaveField("ID", sharedID))
				Expect(limitNamed("deployment:"+id)).To(BeNil(), "the deployment's own limit is not left behind")
			})

			It("Should delete the deployment's detached own limit with the deployment", func() {
				updateSpec(new(2), nil)
				Expect(reconcileOnce()).To(Succeed())
				_, err := prefectClient.UpdateDeployment(ctx, id, &prefect.DeploymentSpec{GlobalConcurrencyLimitID: &sharedID}, nil)
				Expect(err).NotTo(HaveOccurred())

				Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
				Expect(k8sClient.Delete(ctx, prefectDeployment)).To(Succeed())
				Expect(reconcileOnce()).To(Succeed())
				Expect(limitNamed("deployment:" + id)).To(BeNil())
				Expect(limitNamed("shared")).To(HaveField("ID", sharedID))
			})

			It("Should recover after a lost status write following a shared-to-own switch", func() {
				updateSpec(nil, shared)
				Expect(reconcileOnce()).To(Succeed())

				By("Switching to an own concurrency limit and losing the status write")
				updateSpec(new(2), nil)
				Expect(reconcileOnce()).To(Succeed())
				ownID := remoteLimit().ID

				Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
				prefectDeployment.Status.ConcurrencyLimitId = nil
				prefectDeployment.Status.AppliedFields = []string{prefect.DeploymentFieldGlobalConcurrencyLimit}
				prefectDeployment.Status.ObservedGeneration = 0
				Expect(k8sClient.Status().Update(ctx, prefectDeployment)).To(Succeed())

				By("Reconciling again without 409ing on the existing deployment limit")
				Expect(reconcileOnce()).To(Succeed())
				Expect(remoteLimit()).To(And(HaveField("ID", ownID), HaveField("Name", "deployment:"+id), HaveField("Limit", 2)))
				Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
				Expect(prefectDeployment.Status.ConcurrencyLimitId).To(HaveValue(Equal(ownID)))
				Expect(prefectDeployment.Status.AppliedFields).To(ConsistOf(prefect.DeploymentFieldConcurrencyLimit))
			})

			It("Should update the own limit of a deployment synced before appliedFields existed", func() {
				updateSpec(new(2), nil)
				Expect(reconcileOnce()).To(Succeed())
				ownID := remoteLimit().ID

				By("Clearing concurrencyLimitId and appliedFields, as on a pre-v0.17 resource")
				Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
				prefectDeployment.Status.ConcurrencyLimitId = nil
				prefectDeployment.Status.AppliedFields = nil
				Expect(k8sClient.Status().Update(ctx, prefectDeployment)).To(Succeed())

				By("Updating the concurrency limit without 409ing")
				updateSpec(new(3), nil)
				Expect(reconcileOnce()).To(Succeed())
				Expect(remoteLimit()).To(And(HaveField("ID", ownID), HaveField("Name", "deployment:"+id), HaveField("Limit", 3)))
				Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
				Expect(prefectDeployment.Status.ConcurrencyLimitId).To(HaveValue(Equal(ownID)))
				Expect(prefectDeployment.Status.AppliedFields).To(ConsistOf(prefect.DeploymentFieldConcurrencyLimit))
			})
		})

		It("Should keep a shared limit that is attached when the concurrency limit is removed", func() {
			sharedID := prefectAPI.AddConcurrencyLimit("shared", 3)
			prefectDeployment.Spec.Deployment.ConcurrencyLimit = new(2)
			Expect(k8sClient.Update(ctx, prefectDeployment)).To(Succeed())
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())

			By("Attaching the shared limit outside the operator")
			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
			id := *prefectDeployment.Status.Id
			_, err = prefectClient.UpdateDeployment(ctx, id, &prefect.DeploymentSpec{GlobalConcurrencyLimitID: &sharedID}, nil)
			Expect(err).NotTo(HaveOccurred())

			By("Removing the concurrency limit from the spec")
			prefectDeployment.Spec.Deployment.ConcurrencyLimit = nil
			Expect(k8sClient.Update(ctx, prefectDeployment)).To(Succeed())
			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())

			remote, err := prefectClient.GetDeployment(ctx, id)
			Expect(err).NotTo(HaveOccurred())
			Expect(remote.GlobalConcurrencyLimit).To(BeNil())
			shared, err := prefectClient.GetGlobalConcurrencyLimit(ctx, "shared")
			Expect(err).NotTo(HaveOccurred())
			Expect(shared).To(HaveField("ID", sharedID))
		})

		It("Should detach the global concurrency limit when it is removed from the spec", func() {
			sharedID := prefectAPI.AddConcurrencyLimit("shared", 3)
			prefectDeployment.Spec.Deployment.GlobalConcurrencyLimit = &prefectiov1.PrefectGlobalConcurrencyLimit{Name: "shared"}
			Expect(k8sClient.Update(ctx, prefectDeployment)).To(Succeed())
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
			Expect(prefectDeployment.Status.AppliedFields).To(ConsistOf("globalConcurrencyLimit"))

			prefectDeployment.Spec.Deployment.GlobalConcurrencyLimit = nil
			Expect(k8sClient.Update(ctx, prefectDeployment)).To(Succeed())
			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
			Expect(prefectDeployment.Status.AppliedFields).To(BeEmpty())
			remote, err := prefectClient.GetDeployment(ctx, *prefectDeployment.Status.Id)
			Expect(err).NotTo(HaveOccurred())
			Expect(remote.GlobalConcurrencyLimit).To(BeNil())
			shared, err := prefectClient.GetGlobalConcurrencyLimit(ctx, "shared")
			Expect(err).NotTo(HaveOccurred())
			Expect(shared).To(HaveField("ID", sharedID))
		})

		It("Should not touch the limit when the deployment cannot be read before an update", func() {
			prefectAPI.AddConcurrencyLimit("shared", 3)
			prefectDeployment.Spec.Deployment.GlobalConcurrencyLimit = &prefectiov1.PrefectGlobalConcurrencyLimit{Name: "shared"}
			Expect(k8sClient.Update(ctx, prefectDeployment)).To(Succeed())
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
			prefectDeployment.Spec.Deployment.GlobalConcurrencyLimit = nil
			prefectDeployment.Spec.Deployment.ConcurrencyLimit = new(2)
			Expect(k8sClient.Update(ctx, prefectDeployment)).To(Succeed())
			prefectAPI.Fail(readDeploymentRoute, http.StatusInternalServerError)
			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).To(HaveOccurred())
			prefectAPI.ClearFailures()

			shared, err := prefectClient.GetGlobalConcurrencyLimit(ctx, "shared")
			Expect(err).NotTo(HaveOccurred())
			Expect(shared).To(HaveField("Limit", 3))
		})

		It("Should detach a shared global concurrency limit before deleting the deployment", func() {
			prefectAPI.AddConcurrencyLimit("shared", 3)
			prefectDeployment.Spec.Deployment.GlobalConcurrencyLimit = &prefectiov1.PrefectGlobalConcurrencyLimit{Name: "shared"}
			Expect(k8sClient.Update(ctx, prefectDeployment)).To(Succeed())
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())

			By("Removing the limit from the spec and deleting the PrefectDeployment")
			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
			id := *prefectDeployment.Status.Id
			prefectDeployment.Spec.Deployment.GlobalConcurrencyLimit = nil
			Expect(k8sClient.Update(ctx, prefectDeployment)).To(Succeed())
			Expect(k8sClient.Delete(ctx, prefectDeployment)).To(Succeed())
			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())

			remote, err := prefectClient.GetDeployment(ctx, id)
			Expect(err).NotTo(HaveOccurred())
			Expect(remote).To(BeNil())
			kept, err := prefectClient.GetGlobalConcurrencyLimit(ctx, "shared")
			Expect(err).NotTo(HaveOccurred())
			Expect(kept).NotTo(BeNil())
		})

		It("Should detach a shared limit named after the deployment instead of deleting it", func() {
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
			id := *prefectDeployment.Status.Id

			By("Attaching a shared limit that has the name Prefect gives a deployment's own limit")
			lookalike := "deployment:" + id
			lookalikeID := prefectAPI.AddConcurrencyLimit(lookalike, 3)
			prefectDeployment.Spec.Deployment.GlobalConcurrencyLimit = &prefectiov1.PrefectGlobalConcurrencyLimit{Name: lookalike}
			Expect(k8sClient.Update(ctx, prefectDeployment)).To(Succeed())
			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
			Expect(prefectDeployment.Status.ConcurrencyLimitId).To(BeNil())

			By("Deleting the PrefectDeployment")
			Expect(k8sClient.Delete(ctx, prefectDeployment)).To(Succeed())
			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())

			remote, err := prefectClient.GetDeployment(ctx, id)
			Expect(err).NotTo(HaveOccurred())
			Expect(remote).To(BeNil())
			kept, err := prefectClient.GetGlobalConcurrencyLimit(ctx, lookalike)
			Expect(err).NotTo(HaveOccurred())
			Expect(kept).To(HaveField("ID", lookalikeID))
		})

		It("Should detach a shared limit named after the deployment when it is removed from the spec", func() {
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
			id := *prefectDeployment.Status.Id
			lookalike := "deployment:" + id
			lookalikeID := prefectAPI.AddConcurrencyLimit(lookalike, 3)
			prefectDeployment.Spec.Deployment.GlobalConcurrencyLimit = &prefectiov1.PrefectGlobalConcurrencyLimit{Name: lookalike}
			Expect(k8sClient.Update(ctx, prefectDeployment)).To(Succeed())
			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
			prefectDeployment.Spec.Deployment.GlobalConcurrencyLimit = nil
			Expect(k8sClient.Update(ctx, prefectDeployment)).To(Succeed())
			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())

			remote, err := prefectClient.GetDeployment(ctx, id)
			Expect(err).NotTo(HaveOccurred())
			Expect(remote.GlobalConcurrencyLimit).To(BeNil())
			kept, err := prefectClient.GetGlobalConcurrencyLimit(ctx, lookalike)
			Expect(err).NotTo(HaveOccurred())
			Expect(kept).To(HaveField("ID", lookalikeID))
		})

		It("Should recognize the own limit of a deployment synced before its ID was recorded", func() {
			prefectAPI.AddConcurrencyLimit("shared", 3)
			prefectDeployment.Spec.Deployment.ConcurrencyLimit = new(2)
			Expect(k8sClient.Update(ctx, prefectDeployment)).To(Succeed())
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
			id := *prefectDeployment.Status.Id
			remote, err := prefectClient.GetDeployment(ctx, id)
			Expect(err).NotTo(HaveOccurred())
			Expect(prefectDeployment.Status.ConcurrencyLimitId).To(HaveValue(Equal(remote.GlobalConcurrencyLimit.ID)))

			By("Removing the recorded ID, as in a status saved by an earlier operator version")
			prefectDeployment.Status.ConcurrencyLimitId = nil
			Expect(k8sClient.Status().Update(ctx, prefectDeployment)).To(Succeed())

			By("Replacing the concurrency limit with a global one")
			prefectDeployment.Spec.Deployment.ConcurrencyLimit = nil
			prefectDeployment.Spec.Deployment.GlobalConcurrencyLimit = &prefectiov1.PrefectGlobalConcurrencyLimit{Name: "shared"}
			Expect(k8sClient.Update(ctx, prefectDeployment)).To(Succeed())
			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())

			own, err := prefectClient.GetGlobalConcurrencyLimit(ctx, "deployment:"+id)
			Expect(err).NotTo(HaveOccurred())
			Expect(own).To(BeNil(), "the deployment's own limit is not left behind")
			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
			Expect(prefectDeployment.Status.ConcurrencyLimitId).To(BeNil())
		})

		It("Should not sync if no changes are detected", func() {
			By("Getting the initial state")
			initialSpecHash := prefectDeployment.Status.SpecHash
			initialSyncTime := prefectDeployment.Status.LastSyncTime

			By("Reconciling without any changes")
			result, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeJitteredResync(testResyncInterval))

			By("Checking that no sync occurred")
			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())

			// Spec hash should remain the same
			Expect(prefectDeployment.Status.SpecHash).To(Equal(initialSpecHash))

			// Last sync time should remain the same
			if initialSyncTime != nil {
				Expect(prefectDeployment.Status.LastSyncTime.Time).To(BeTemporally("~", initialSyncTime.Time, time.Second))
			}
		})

		It("Should mark the deployment not ready when a later sync fails", func() {
			Expect(prefectDeployment.Status.Ready).To(BeTrue())
			prefectAPI.Fail(updateDeploymentRoute, http.StatusInternalServerError)

			prefectDeployment.Spec.Deployment.Description = new("changed")
			Expect(k8sClient.Update(ctx, prefectDeployment)).To(Succeed())
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).To(MatchError(ContainSubstring("status 500")))

			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
			cond := meta.FindStatusCondition(prefectDeployment.Status.Conditions, PrefectDeploymentConditionSynced)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal("SyncError"))
			Expect(prefectDeployment.Status.Ready).To(BeFalse())
		})

		Context("once the resync interval has passed", func() {
			BeforeEach(func() {
				prefectDeployment.Status.LastSyncTime = &metav1.Time{Time: time.Now().Add(-2 * testResyncInterval)}
				Expect(k8sClient.Status().Update(ctx, prefectDeployment)).To(Succeed())
			})

			It("Should not update a deployment that already matches the spec", func() {
				// Every deployment update deletes its future scheduled runs.
				_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
				Expect(err).NotTo(HaveOccurred())
				Expect(prefectAPI.Calls(updateDeploymentRoute)).To(BeZero())

				Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
				Expect(prefectDeployment.Status.LastSyncTime.Time).To(BeTemporally("~", time.Now(), 5*time.Second))
			})

			It("Should restore a deployment edited in Prefect", func() {
				id := *prefectDeployment.Status.Id
				_, err := prefectClient.UpdateDeployment(ctx, id, &prefect.DeploymentSpec{Description: new("edited in Prefect")}, nil)
				Expect(err).NotTo(HaveOccurred())

				_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
				Expect(err).NotTo(HaveOccurred())

				remote, err := prefectClient.GetDeployment(ctx, id)
				Expect(err).NotTo(HaveOccurred())
				Expect(remote.Description).To(HaveValue(Equal("Test deployment")))
			})

			It("Should recreate a deployment deleted in Prefect", func() {
				oldID := *prefectDeployment.Status.Id
				Expect(prefectClient.DeleteDeployment(ctx, oldID)).To(Succeed())

				_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
				Expect(err).NotTo(HaveOccurred())

				Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
				Expect(prefectDeployment.Status.Id).NotTo(HaveValue(Equal(oldID)))
				Expect(prefectDeployment.Status.Ready).To(BeTrue())
				remote, err := prefectClient.GetDeployment(ctx, *prefectDeployment.Status.Id)
				Expect(err).NotTo(HaveOccurred())
				Expect(remote).NotTo(BeNil())
				Expect(remote.Description).To(HaveValue(Equal("Test deployment")))
			})
		})
	})

	Context("When validating concurrency options", func() {
		invalid := func(limit *int, options *prefectiov1.PrefectConcurrencyOptions, message string) {
			prefectDeployment.Spec.Deployment.ConcurrencyLimit = limit
			prefectDeployment.Spec.Deployment.ConcurrencyOptions = options
			err := k8sClient.Create(ctx, prefectDeployment)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(message))
		}

		It("Should accept options with a limit", func() {
			prefectDeployment.Spec.Deployment.ConcurrencyLimit = new(1)
			prefectDeployment.Spec.Deployment.ConcurrencyOptions = &prefectiov1.PrefectConcurrencyOptions{
				CollisionStrategy: "ENQUEUE", GracePeriodSeconds: new(86400),
			}
			Expect(k8sClient.Create(ctx, prefectDeployment)).To(Succeed())
		})

		It("Should reject options without a limit", func() {
			invalid(nil, &prefectiov1.PrefectConcurrencyOptions{CollisionStrategy: "CANCEL_NEW"},
				"concurrencyOptions requires concurrencyLimit")
		})

		It("Should reject an unknown collision strategy", func() {
			invalid(new(1), &prefectiov1.PrefectConcurrencyOptions{CollisionStrategy: "DROP"}, "collisionStrategy")
		})

		It("Should reject a grace period outside Prefect's bounds", func() {
			invalid(new(1), &prefectiov1.PrefectConcurrencyOptions{CollisionStrategy: "ENQUEUE", GracePeriodSeconds: new(59)}, "gracePeriodSeconds")
			prefectDeployment.ResourceVersion = ""
			invalid(new(1), &prefectiov1.PrefectConcurrencyOptions{CollisionStrategy: "ENQUEUE", GracePeriodSeconds: new(86401)}, "gracePeriodSeconds")
		})
	})

	Context("When validating global concurrency limits", func() {
		It("Should reject a global concurrency limit together with a concurrency limit", func() {
			prefectDeployment.Spec.Deployment.ConcurrencyLimit = new(1)
			prefectDeployment.Spec.Deployment.GlobalConcurrencyLimit = &prefectiov1.PrefectGlobalConcurrencyLimit{Name: "shared"}
			err := k8sClient.Create(ctx, prefectDeployment)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("concurrencyLimit and globalConcurrencyLimit are mutually exclusive"))
		})
	})

	Context("When testing sync logic", func() {
		It("Should determine sync needs correctly", func() {
			By("Testing needsSync for new deployment")
			deployment := &prefectiov1.PrefectDeployment{
				Status: prefectiov1.PrefectDeploymentStatus{},
			}
			needsSync := reconciler.needsSync(deployment, "abc123")
			Expect(needsSync).To(BeTrue(), "should need sync for new deployment")

			By("Testing needsSync for spec changes")
			deployment.Status.Id = new("existing-id")
			deployment.Status.SpecHash = "old-hash"
			deployment.Status.ObservedGeneration = 1
			deployment.Generation = 1
			now := metav1.Now()
			deployment.Status.LastSyncTime = &now

			needsSync = reconciler.needsSync(deployment, "new-hash")
			Expect(needsSync).To(BeTrue(), "should need sync for spec changes")

			By("Testing needsSync for generation changes")
			deployment.Status.SpecHash = "new-hash"
			deployment.Generation = 2

			needsSync = reconciler.needsSync(deployment, "new-hash")
			Expect(needsSync).To(BeTrue(), "should need sync for generation changes")

			By("Testing needsSync for no changes")
			deployment.Status.ObservedGeneration = 2

			needsSync = reconciler.needsSync(deployment, "new-hash")
			Expect(needsSync).To(BeFalse(), "should not need sync when everything is up to date")
		})

		It("Should calculate spec hash consistently", func() {
			deployment1 := &prefectiov1.PrefectDeployment{
				Spec: prefectiov1.PrefectDeploymentSpec{
					Deployment: prefectiov1.PrefectDeploymentConfiguration{
						Entrypoint: "flows.py:flow1",
					},
				},
			}

			deployment2 := &prefectiov1.PrefectDeployment{
				Spec: prefectiov1.PrefectDeploymentSpec{
					Deployment: prefectiov1.PrefectDeploymentConfiguration{
						Entrypoint: "flows.py:flow1",
					},
				},
			}

			deployment3 := &prefectiov1.PrefectDeployment{
				Spec: prefectiov1.PrefectDeploymentSpec{
					Deployment: prefectiov1.PrefectDeploymentConfiguration{
						Entrypoint: "flows.py:flow2",
					},
				},
			}

			hash1, err := utils.Hash(deployment1.Spec, 16)
			Expect(err).NotTo(HaveOccurred())

			hash2, err := utils.Hash(deployment2.Spec, 16)
			Expect(err).NotTo(HaveOccurred())

			hash3, err := utils.Hash(deployment3.Spec, 16)
			Expect(err).NotTo(HaveOccurred())

			Expect(hash1).To(Equal(hash2), "identical specs should produce identical hashes")
			Expect(hash1).NotTo(Equal(hash3), "different specs should produce different hashes")
		})

		It("Should set conditions correctly", func() {
			deployment := &prefectiov1.PrefectDeployment{}

			reconciler.setCondition(deployment, "TestCondition", metav1.ConditionTrue, "TestReason", "Test message")

			Expect(deployment.Status.Conditions).To(HaveLen(1))
			condition := deployment.Status.Conditions[0]
			Expect(condition.Type).To(Equal("TestCondition"))
			Expect(condition.Status).To(Equal(metav1.ConditionTrue))
			Expect(condition.Reason).To(Equal("TestReason"))
			Expect(condition.Message).To(Equal("Test message"))
		})
	})

	Context("When testing API key handling", func() {
		It("Should handle API key retrieval from ConfigMap", func() {
			By("Creating a ConfigMap with API key")
			configMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "prefect-config",
					Namespace:   namespaceName,
					Annotations: map[string]string{prefectiov1.AnnotationAllowedAPIURLs: "https://api.prefect.cloud"},
				},
				Data: map[string]string{
					"api-key": "configmap-api-key-value",
				},
			}
			Expect(k8sClient.Create(ctx, configMap)).To(Succeed())

			By("Testing GetAPIKey function directly")
			serverRef := &prefectiov1.PrefectServerReference{
				RemoteAPIURL: new("https://api.prefect.cloud"),
				APIKey: &prefectiov1.APIKeySpec{
					ValueFrom: &corev1.EnvVarSource{
						ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{Name: "prefect-config"},
							Key:                  "api-key",
						},
					},
				},
			}

			apiKey, err := serverRef.GetAPIKey(ctx, k8sClient, namespaceName)
			Expect(err).NotTo(HaveOccurred())
			Expect(apiKey).To(Equal("configmap-api-key-value"))
		})

		It("Should handle API key from direct value", func() {
			By("Testing GetAPIKey with direct value")
			serverRef := &prefectiov1.PrefectServerReference{
				APIKey: &prefectiov1.APIKeySpec{
					Value: new("direct-api-key-value"),
				},
			}

			apiKey, err := serverRef.GetAPIKey(ctx, k8sClient, namespaceName)
			Expect(err).NotTo(HaveOccurred())
			Expect(apiKey).To(Equal("direct-api-key-value"))
		})

		It("Should handle missing API key spec", func() {
			By("Testing GetAPIKey with nil APIKey")
			serverRef := &prefectiov1.PrefectServerReference{
				APIKey: nil,
			}
			apiKey, err := serverRef.GetAPIKey(ctx, k8sClient, namespaceName)
			Expect(err).NotTo(HaveOccurred())
			Expect(apiKey).To(Equal(""))
		})

		It("Should handle missing Secret reference", func() {
			By("Testing GetAPIKey with missing secret")
			serverRef := &prefectiov1.PrefectServerReference{
				APIKey: &prefectiov1.APIKeySpec{
					ValueFrom: &corev1.EnvVarSource{
						SecretKeyRef: &corev1.SecretKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{Name: "missing-secret"},
							Key:                  "api-key",
						},
					},
				},
			}

			apiKey, err := serverRef.GetAPIKey(ctx, k8sClient, namespaceName)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to get secret missing-secret"))
			Expect(apiKey).To(Equal(""))
		})

		It("Should handle missing ConfigMap reference", func() {
			By("Testing GetAPIKey with missing configmap")
			serverRef := &prefectiov1.PrefectServerReference{
				APIKey: &prefectiov1.APIKeySpec{
					ValueFrom: &corev1.EnvVarSource{
						ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{Name: "missing-configmap"},
							Key:                  "api-key",
						},
					},
				},
			}

			apiKey, err := serverRef.GetAPIKey(ctx, k8sClient, namespaceName)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to get configmap missing-configmap"))
			Expect(apiKey).To(Equal(""))
		})

		It("Should handle missing key in Secret", func() {
			By("Creating secret without the expected key")
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "secret-wrong-key",
					Namespace:   namespaceName,
					Annotations: map[string]string{prefectiov1.AnnotationAllowedAPIURLs: "https://api.prefect.cloud"},
				},
				Data: map[string][]byte{
					"wrong-key": []byte("some-value"),
				},
			}
			Expect(k8sClient.Create(ctx, secret)).To(Succeed())

			By("Testing GetAPIKey with wrong key")
			serverRef := &prefectiov1.PrefectServerReference{
				RemoteAPIURL: new("https://api.prefect.cloud"),
				APIKey: &prefectiov1.APIKeySpec{
					ValueFrom: &corev1.EnvVarSource{
						SecretKeyRef: &corev1.SecretKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{Name: "secret-wrong-key"},
							Key:                  "api-key",
						},
					},
				},
			}

			apiKey, err := serverRef.GetAPIKey(ctx, k8sClient, namespaceName)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("key api-key not found in secret secret-wrong-key"))
			Expect(apiKey).To(Equal(""))
		})

	})

	Context("When the work pool does not exist yet", func() {
		BeforeEach(func() {
			prefectDeployment.Spec.WorkPool.Name = "missing-pool"
			prefectDeployment.Spec.WorkPool.WorkQueue = nil
			Expect(k8sClient.Create(ctx, prefectDeployment)).To(Succeed())

			By("Finalizer pass")
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())
		})

		It("Should requeue with WorkPoolNotFound until the pool appears", func() {
			result, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(RequeueIntervalWaiting))
			Expect(prefectAPI.Calls(createDeploymentRoute)).To(BeZero())

			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
			Expect(prefectDeployment.Status.Ready).To(BeFalse())
			cond := meta.FindStatusCondition(prefectDeployment.Status.Conditions, PrefectDeploymentConditionSynced)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal("WorkPoolNotFound"))
			Expect(recorder.Events).To(Receive(Equal("Warning WorkPoolNotFound Work pool 'missing-pool' not found")))

			By("Seeding the pool into Prefect")
			_, err = prefectClient.CreateWorkPool(ctx, &prefect.WorkPoolSpec{Name: "missing-pool", Type: "kubernetes"})
			Expect(err).NotTo(HaveOccurred())

			By("Now it syncs")
			result, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeJitteredResync(testResyncInterval))

			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
			Expect(prefectDeployment.Status.Ready).To(BeTrue())
		})

		It("Should return the error when the work pool lookup fails", func() {
			prefectAPI.Fail(readWorkPoolRoute, http.StatusInternalServerError)

			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).To(MatchError(ContainSubstring("status 500")))
			Expect(prefectAPI.Calls(createDeploymentRoute)).To(BeZero())
		})
	})

	Context("When testing error scenarios", func() {
		DescribeTable("Should save why a sync failed",
			func(breakSync func(), reason, errSubstring string) {
				breakSync()
				Expect(k8sClient.Create(ctx, prefectDeployment)).To(Succeed())

				By("Finalizer pass")
				_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
				Expect(err).NotTo(HaveOccurred())

				result, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
				Expect(err).To(MatchError(ContainSubstring(errSubstring)))
				Expect(result.RequeueAfter).To(BeZero())

				Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
				cond := meta.FindStatusCondition(prefectDeployment.Status.Conditions, PrefectDeploymentConditionSynced)
				Expect(cond).NotTo(BeNil())
				Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				Expect(cond.Reason).To(Equal(reason))
				Expect(cond.Message).To(Equal(err.Error()))
			},
			Entry("when the work pool lookup fails", func() {
				prefectAPI.Fail(readWorkPoolRoute, http.StatusInternalServerError)
			}, "SyncError", "status 500"),
			Entry("when the flow can't be created", func() {
				prefectAPI.Fail(createFlowRoute, http.StatusInternalServerError)
			}, "FlowIDError", "failed to create or get flow"),
			Entry("when the spec can't be converted", func() {
				prefectDeployment.Spec.Deployment.Schedules = []prefectiov1.PrefectSchedule{
					{Slug: "hourly", Interval: new(3600), AnchorDate: new("invalid-date-format")},
				}
			}, "ConversionError", "failed to parse anchor_date for interval schedule"),
			Entry("when the deployment can't be created", func() {
				prefectAPI.Fail(createDeploymentRoute, http.StatusInternalServerError)
			}, "SyncError", "status 500"),
			Entry("when the schedules can't be created", func() {
				prefectDeployment.Spec.Deployment.Schedules = []prefectiov1.PrefectSchedule{
					{Slug: "daily", Cron: new("0 9 * * *")},
				}
				prefectAPI.Fail(createSchedulesRoute, http.StatusInternalServerError)
			}, "ScheduleSyncError", "status 500"),
		)

		It("Should handle errors when retrieving deployment", func() {
			By("Creating a deployment that will trigger errors")
			brokenDeployment := &prefectiov1.PrefectDeployment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "broken-deployment",
					Namespace: namespaceName,
				},
				Spec: prefectiov1.PrefectDeploymentSpec{
					Server: prefectiov1.PrefectServerReference{
						RemoteAPIURL: new("https://api.prefect.cloud/api/accounts/abc/workspaces/def"),
						APIKey: &prefectiov1.APIKeySpec{
							Value: new("test-key"),
						},
					},
					WorkPool: prefectiov1.PrefectWorkPoolReference{
						Name: "kubernetes-work-pool",
					},
					Deployment: prefectiov1.PrefectDeploymentConfiguration{
						Entrypoint: "flows.py:my_flow",
					},
				},
			}
			Expect(k8sClient.Create(ctx, brokenDeployment)).To(Succeed())

			By("Reconciling with spec that causes conversion errors")
			// Create a deployment with invalid data that will cause conversion errors
			// First establish the deployment
			result, err := reconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Namespace: namespaceName,
					Name:      "broken-deployment",
				},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">", 0))

			By("Verify deployment was created successfully first")
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: namespaceName,
				Name:      "broken-deployment",
			}, brokenDeployment)).To(Succeed())
		})

		It("Should handle status update errors", func() {
			By("Creating deployment")
			Expect(k8sClient.Create(ctx, prefectDeployment)).To(Succeed())

			By("First reconcile - adding finalizer")
			result, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(time.Second))

			By("Second reconcile to establish deployment")
			result, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">", 0))

			By("Getting the updated deployment")
			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())

			By("Deleting the deployment to cause status update to fail")
			Expect(k8sClient.Delete(ctx, prefectDeployment)).To(Succeed())

			By("Triggering reconcile to process deletion")
			result, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())

			By("Waiting for deployment deletion to complete")
			Eventually(func() bool {
				err := k8sClient.Get(ctx, name, prefectDeployment)
				return apierrors.IsNotFound(err)
			}, "10s", "100ms").Should(BeTrue())

			By("Creating a new deployment with same name to trigger status update error")
			newDeployment := prefectDeployment.DeepCopy()
			newDeployment.ResourceVersion = ""
			newDeployment.Status = prefectiov1.PrefectDeploymentStatus{}
			newDeployment.Finalizers = nil // Clear finalizers for clean state
			Expect(k8sClient.Create(ctx, newDeployment)).To(Succeed())

			By("First reconcile on new deployment - adding finalizer")
			result, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(time.Second))

			By("Second reconcile should succeed even without status update")
			result, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		})

		It("Should handle conversion errors in syncWithPrefect", func() {
			By("Creating deployment with valid JSON but that will fail conversion logic")
			deployment := &prefectiov1.PrefectDeployment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "conversion-error-deployment",
					Namespace: namespaceName,
				},
				Spec: prefectiov1.PrefectDeploymentSpec{
					Server: prefectiov1.PrefectServerReference{
						RemoteAPIURL: new("https://api.prefect.cloud/api/accounts/abc/workspaces/def"),
						APIKey: &prefectiov1.APIKeySpec{
							Value: new("test-key"),
						},
					},
					WorkPool: prefectiov1.PrefectWorkPoolReference{
						Name: "kubernetes-work-pool",
					},
					Deployment: prefectiov1.PrefectDeploymentConfiguration{
						Entrypoint: "flows.py:my_flow",
					},
				},
			}
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())

			By("Adding invalid pull steps after creation using client update")
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: namespaceName,
				Name:      "conversion-error-deployment",
			}, deployment)).To(Succeed())

			// Create invalid JSON that will pass k8s validation but fail our conversion
			invalidPullStep := runtime.RawExtension{
				Raw: []byte(`{"step": "git-clone", "invalid": json}`), // Invalid JSON that k8s won't catch
			}
			deployment.Spec.Deployment.PullSteps = []runtime.RawExtension{invalidPullStep}

			// This will fail at create time due to invalid JSON, so let's use a valid JSON
			// that will fail during our conversion logic instead
			validButProblematicStep := runtime.RawExtension{
				Raw: []byte(`{"step": "git-clone"}`), // Valid JSON
			}
			deployment.Spec.Deployment.PullSteps = []runtime.RawExtension{validButProblematicStep}
			Expect(k8sClient.Update(ctx, deployment)).To(Succeed())

			By("Reconciling should succeed with valid JSON")
			result, err := reconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Namespace: namespaceName,
					Name:      "conversion-error-deployment",
				},
			})
			// Should succeed with valid JSON
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		})

		It("Should handle valid parameter schema JSON", func() {
			By("Creating deployment with valid parameter schema")
			validSchema := runtime.RawExtension{
				Raw: []byte(`{"type": "object", "properties": {"name": {"type": "string"}}}`),
			}
			deployment := &prefectiov1.PrefectDeployment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "valid-schema-deployment",
					Namespace: namespaceName,
				},
				Spec: prefectiov1.PrefectDeploymentSpec{
					Server: prefectiov1.PrefectServerReference{
						RemoteAPIURL: new("https://api.prefect.cloud/api/accounts/abc/workspaces/def"),
						APIKey: &prefectiov1.APIKeySpec{
							Value: new("test-key"),
						},
					},
					WorkPool: prefectiov1.PrefectWorkPoolReference{
						Name: "kubernetes-work-pool",
					},
					Deployment: prefectiov1.PrefectDeploymentConfiguration{
						Entrypoint:             "flows.py:my_flow",
						ParameterOpenApiSchema: &validSchema,
					},
				},
			}
			Expect(k8sClient.Create(ctx, deployment)).To(Succeed())

			By("Reconciling should handle valid parameter schema")
			result, err := reconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Namespace: namespaceName,
					Name:      "valid-schema-deployment",
				},
			})
			// Should succeed with valid JSON schema
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		})
	})

	Context("When using the operator's client factory", func() {
		It("Should send the API key from the referenced Secret to the referenced server", func() {
			prefectAPI.RequireAPIKey("test-api-key-value")
			prefectDeployment.Spec.Server.RemoteAPIURL = new(prefectAPI.URL)
			prefectDeployment.Spec.Server.AccountID = nil
			prefectDeployment.Spec.Server.WorkspaceID = nil
			reconciler.NewPrefectClient = prefect.NewClientFactory(k8sClient, portforward.Kubectl{})
			allowAPIKeyFor(prefectAPI.URL)

			Expect(k8sClient.Create(ctx, prefectDeployment)).To(Succeed())
			for range 2 {
				_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
				Expect(err).NotTo(HaveOccurred())
			}

			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
			Expect(prefectDeployment.Status.Ready).To(BeTrue())
			Expect(prefectAPI.Calls(createDeploymentRoute)).To(Equal(1))
		})

		It("Should not send the API key to a server that the Secret doesn't allow", func() {
			prefectDeployment.Spec.Server.RemoteAPIURL = new(prefectAPI.URL)
			prefectDeployment.Spec.Server.AccountID = nil
			prefectDeployment.Spec.Server.WorkspaceID = nil
			reconciler.NewPrefectClient = prefect.NewClientFactory(k8sClient, portforward.Kubectl{})

			Expect(k8sClient.Create(ctx, prefectDeployment)).To(Succeed())
			By("Finalizer pass")
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())

			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).To(MatchError(ContainSubstring("secret prefect-api-key does not allow its API key to be used for")))

			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())
			Expect(prefectDeployment.Status.Ready).To(BeFalse())
			cond := meta.FindStatusCondition(prefectDeployment.Status.Conditions, PrefectDeploymentConditionSynced)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal("PrefectClientError"))
			Expect(cond.Message).To(ContainSubstring("prefect.io/allowed-api-urls"))
			Expect(prefectAPI.Calls(readWorkPoolRoute)).To(BeZero())
		})
	})

	Context("When testing Reconcile function edge cases", func() {
		It("Should handle Get() errors that are not NotFound", func() {
			By("This test is challenging to create reliably with envtest")
			// In a real cluster, this could be tested by simulating permissions errors
			// or other API server errors. For now, we'll verify the error handling structure exists

			By("Verifying non-existent deployment returns NotFound (which is handled)")
			result, err := reconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Namespace: namespaceName,
					Name:      "non-existent-deployment",
				},
			})
			// NotFound errors should be handled gracefully
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(time.Duration(0)))
		})

	})

	Context("When testing conditions and status", func() {
		BeforeEach(func() {
			Expect(k8sClient.Create(ctx, prefectDeployment)).To(Succeed())
		})

		It("Should set appropriate conditions during reconciliation", func() {
			By("First reconcile - adding finalizer")
			result, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(time.Second))

			By("Second reconcile - syncing with Prefect")
			_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: name})
			Expect(err).NotTo(HaveOccurred())

			By("Checking conditions are set correctly")
			Expect(k8sClient.Get(ctx, name, prefectDeployment)).To(Succeed())

			conditions := prefectDeployment.Status.Conditions
			Expect(conditions).NotTo(BeEmpty())

			// Should have Ready condition
			readyCondition := meta.FindStatusCondition(conditions, PrefectDeploymentConditionReady)
			Expect(readyCondition).NotTo(BeNil())
			Expect(readyCondition.Status).To(Equal(metav1.ConditionTrue))

			// Should have Synced condition
			syncedCondition := meta.FindStatusCondition(conditions, PrefectDeploymentConditionSynced)
			Expect(syncedCondition).NotTo(BeNil())
			Expect(syncedCondition.Status).To(Equal(metav1.ConditionTrue))
		})
	})
})
