package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	prefectiov1 "github.com/PrefectHQ/prefect-operator/api/v1"
	"github.com/PrefectHQ/prefect-operator/internal/prefect"
	"github.com/PrefectHQ/prefect-operator/internal/utils"
)

const (
	// PrefectDeploymentFinalizer is the finalizer used to ensure cleanup of Prefect deployments
	PrefectDeploymentFinalizer = "prefect.io/deployment-cleanup"

	// PrefectDeploymentConditionReady indicates the deployment is ready
	PrefectDeploymentConditionReady = "Ready"

	// PrefectDeploymentConditionSynced indicates the deployment is synced with Prefect API
	PrefectDeploymentConditionSynced = "Synced"

	// PrefectDeploymentConditionServerAvailable indicates the Prefect server is available
	PrefectDeploymentConditionServerAvailable = "ServerAvailable"

	// PrefectDeploymentConditionWorkPoolAvailable indicates the referenced work pool is available
	PrefectDeploymentConditionWorkPoolAvailable = "WorkPoolAvailable"

	// RequeueIntervalError is the interval for requeuing on errors
	RequeueIntervalError = 30 * time.Second

	// RequeueIntervalWaiting is how often a resource checks Prefect again for
	// an object it depends on that doesn't exist yet, such as a work pool.
	// When a PrefectWorkPool or PrefectDeployment creates that object, a watch
	// triggers the reconcile sooner. The interval covers objects created
	// outside the operator.
	RequeueIntervalWaiting = 30 * time.Second
)

// PrefectDeploymentReconciler reconciles a PrefectDeployment object
type PrefectDeploymentReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// NewPrefectClient returns a client for the Prefect server that a
	// resource references.
	NewPrefectClient prefect.ClientFactory
	// DefaultResyncInterval is the fallback drift-detection interval used when a
	// PrefectDeployment does not set spec.interval.
	DefaultResyncInterval time.Duration
	// Recorder emits Kubernetes events on the resources this controller
	// reconciles.
	Recorder events.EventRecorder
}

// resyncInterval returns the effective drift-detection interval for the
// deployment: its spec.interval when set, otherwise the operator default.
func (r *PrefectDeploymentReconciler) resyncInterval(deployment *prefectiov1.PrefectDeployment) time.Duration {
	return utils.ResyncInterval(deployment.Spec.Interval, r.DefaultResyncInterval)
}

//+kubebuilder:rbac:groups=prefect.io,resources=prefectdeployments,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=prefect.io,resources=prefectdeployments/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=prefect.io,resources=prefectdeployments/finalizers,verbs=update
//+kubebuilder:rbac:groups=prefect.io,resources=prefectworkpools,verbs=get;list;watch
//+kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile handles the reconciliation of a PrefectDeployment
func (r *PrefectDeploymentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := log.FromContext(ctx)
	log.V(1).Info("Reconciling PrefectDeployment", "request", req)

	var deployment prefectiov1.PrefectDeployment
	if err := r.Get(ctx, req.NamespacedName, &deployment); err != nil {
		if apierrors.IsNotFound(err) {
			log.V(1).Info("PrefectDeployment not found, ignoring", "request", req)
			return ctrl.Result{}, nil
		}
		log.Error(err, "Failed to get PrefectDeployment", "request", req)
		return ctrl.Result{}, err
	}

	// Handle deletion
	if deployment.DeletionTimestamp != nil {
		return r.handleDeletion(ctx, &deployment)
	}

	// Ensure finalizer is present
	if !controllerutil.ContainsFinalizer(&deployment, PrefectDeploymentFinalizer) {
		controllerutil.AddFinalizer(&deployment, PrefectDeploymentFinalizer)
		if err := r.Update(ctx, &deployment); err != nil {
			log.Error(err, "Failed to add finalizer", "deployment", deployment.Name)
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}

	specHash, err := utils.Hash(deployment.Spec, 16)
	if err != nil {
		log.Error(err, "Failed to calculate spec hash", "deployment", deployment.Name)
		return ctrl.Result{}, err
	}

	if r.needsSync(&deployment, specHash) {
		log.Info("Starting sync with Prefect API", "deployment", deployment.Name)
		result, err := r.syncWithPrefect(ctx, &deployment)
		if err != nil {
			return result, err
		}
		return result, nil
	}

	return ctrl.Result{RequeueAfter: utils.NextResyncDelay(deployment.Status.LastSyncTime, r.resyncInterval(&deployment))}, nil
}

// needsSync determines if the deployment needs to be synced with Prefect API
func (r *PrefectDeploymentReconciler) needsSync(deployment *prefectiov1.PrefectDeployment, currentSpecHash string) bool {
	if deployment.Status.Id == nil || *deployment.Status.Id == "" {
		return true
	}

	if deployment.Status.SpecHash != currentSpecHash {
		return true
	}

	if deployment.Status.ObservedGeneration < deployment.Generation {
		return true
	}

	// Drift detection: re-check Prefect once the resync interval has elapsed so
	// out-of-band edits/deletes are corrected.
	if deployment.Status.LastSyncTime == nil {
		return true
	}

	return time.Since(deployment.Status.LastSyncTime.Time) >= r.resyncInterval(deployment)
}

// syncWithPrefect syncs the deployment with the Prefect API
func (r *PrefectDeploymentReconciler) syncWithPrefect(ctx context.Context, deployment *prefectiov1.PrefectDeployment) (ctrl.Result, error) {
	log := log.FromContext(ctx)

	prefectClient, err := r.NewPrefectClient(ctx, &deployment.Spec.Server, deployment.Namespace)
	if err != nil {
		log.Error(err, "Failed to create Prefect client", "deployment", deployment.Name)
		return r.syncFailed(ctx, deployment, "PrefectClientError", err)
	}
	defer prefectClient.Close()

	// Requeue until the referenced work pool exists (e.g. its PrefectWorkPool
	// hasn't reconciled yet). Any other failure of the lookup is a sync error.
	workPool, err := prefectClient.GetWorkPool(ctx, deployment.Spec.WorkPool.Name)
	if err != nil {
		log.Error(err, "Failed to get work pool from Prefect", "deployment", deployment.Name, "workPool", deployment.Spec.WorkPool.Name)
		return r.syncFailed(ctx, deployment, "SyncError", err)
	}
	if workPool == nil {
		log.V(1).Info("Work pool not found, requeuing", "deployment", deployment.Name, "workPool", deployment.Spec.WorkPool.Name)
		r.notSynced(ctx, deployment, "WorkPoolNotFound", fmt.Sprintf("Work pool '%s' not found", deployment.Spec.WorkPool.Name))
		return ctrl.Result{RequeueAfter: RequeueIntervalWaiting}, nil
	}

	flowID, err := prefect.GetFlowIDFromDeployment(ctx, prefectClient, deployment)
	if err != nil {
		log.Error(err, "Failed to get flow ID", "deployment", deployment.Name)
		return r.syncFailed(ctx, deployment, "FlowIDError", err)
	}

	deploymentSpec, err := prefect.ConvertToDeploymentSpec(deployment, flowID)
	if err != nil {
		log.Error(err, "Failed to convert deployment spec", "deployment", deployment.Name)
		return r.syncFailed(ctx, deployment, "ConversionError", err)
	}

	if limit := deployment.Spec.Deployment.GlobalConcurrencyLimit; limit != nil {
		limitID, err := prefect.GetGlobalConcurrencyLimitID(ctx, prefectClient, limit.Name)
		if err != nil {
			log.Error(err, "Failed to resolve global concurrency limit", "deployment", deployment.Name)
			return r.syncFailed(ctx, deployment, "GlobalConcurrencyLimitError", err)
		}
		deploymentSpec.GlobalConcurrencyLimitID = &limitID
	}

	desiredSchedules := deploymentSpec.Schedules
	deploymentSpec.Schedules = nil

	// Fields declared on the last sync (status.appliedFields) but removed from
	// the spec are cleared in Prefect instead of keeping their old value.
	declared := declaredDeploymentFields(deployment.Spec)
	var clears []string
	for _, f := range deployment.Status.AppliedFields {
		if !slices.Contains(declared, f) {
			clears = append(clears, f)
		}
	}
	if deploymentSpec.GlobalConcurrencyLimitID != nil {
		clears = slices.DeleteFunc(clears, func(f string) bool { return f == prefect.DeploymentFieldConcurrencyLimit })
	}

	var remote *prefect.Deployment
	if deployment.Status.Id != nil && *deployment.Status.Id != "" {
		remote, err = prefectClient.GetDeployment(ctx, *deployment.Status.Id)
		if err != nil {
			log.Error(err, "Failed to get deployment from Prefect", "deployment", deployment.Name)
			return r.syncFailed(ctx, deployment, "SyncError", err)
		}
	}
	// Prefect's create call updates an existing deployment with the same flow
	// and name, and sets or rewrites the limit attached to it, even a shared
	// one. Such a deployment is updated like one the operator created.
	adopted := false
	if remote == nil {
		remote, err = prefectClient.GetDeploymentByName(ctx, deploymentSpec.Name, flowID)
		if err != nil {
			log.Error(err, "Failed to look up deployment by name in Prefect", "deployment", deployment.Name)
			return r.syncFailed(ctx, deployment, "SyncError", err)
		}
		adopted = remote != nil
	}
	ownLimitID := ownConcurrencyLimitID(deployment, remote, adopted)

	var prefectDeployment *prefect.Deployment
	if remote != nil {
		// The update may create the deployment's own limit again, which fails
		// while a detached one still has its name.
		ownLimitID, err = deleteDetachedConcurrencyLimit(ctx, prefectClient, deployment, remote, ownLimitID)
		if err != nil {
			log.Error(err, "Failed to delete the deployment's detached concurrency limit", "deployment", deployment.Name)
			return r.syncFailed(ctx, deployment, "SyncError", err)
		}
		// Skip the update when nothing changed: every update deletes the
		// deployment's future auto-scheduled runs.
		if prefect.DeploymentUpToDate(remote, deploymentSpec, ownLimitID) && prefect.DeploymentClearsApplied(remote, clears, ownLimitID) {
			log.Info("Prefect deployment already up to date, skipping update", "deployment", deployment.Name)
			prefectDeployment = remote
		} else {
			clears = concurrencyLimitClears(remote, ownLimitID, deploymentSpec, clears)
			prefectDeployment, err = prefectClient.UpdateDeployment(ctx, remote.ID, deploymentSpec, clears)
			if errors.Is(err, prefect.ErrNotFound) {
				prefectDeployment, err = prefectClient.CreateOrUpdateDeployment(ctx, deploymentSpec)
			}
		}
	} else {
		prefectDeployment, err = prefectClient.CreateOrUpdateDeployment(ctx, deploymentSpec)
	}
	if err != nil {
		log.Error(err, "Failed to create or update deployment in Prefect", "deployment", deployment.Name)
		return r.syncFailed(ctx, deployment, "SyncError", err)
	}
	if deploymentSpec.ConcurrencyLimit != nil && prefectDeployment.GlobalConcurrencyLimit != nil {
		ownLimitID = prefectDeployment.GlobalConcurrencyLimit.ID
	}
	// Attaching a global limit detaches the deployment's own limit without
	// deleting it.
	if _, err := deleteDetachedConcurrencyLimit(ctx, prefectClient, deployment, prefectDeployment, ownLimitID); err != nil {
		log.Error(err, "Failed to delete the deployment's detached concurrency limit", "deployment", deployment.Name)
		return r.syncFailed(ctx, deployment, "SyncError", err)
	}

	if err := r.reconcileSchedules(ctx, prefectClient, prefectDeployment.ID, desiredSchedules); err != nil {
		log.Error(err, "Failed to reconcile deployment schedules", "deployment", deployment.Name)
		return r.syncFailed(ctx, deployment, "ScheduleSyncError", err)
	}

	prefect.UpdateDeploymentStatus(deployment, prefectDeployment)

	specHash, err := utils.Hash(deployment.Spec, 16)
	if err != nil {
		log.Error(err, "Failed to calculate spec hash", "deployment", deployment.Name)
		return ctrl.Result{}, err
	}
	deployment.Status.SpecHash = specHash
	deployment.Status.AppliedFields = declared
	deployment.Status.ObservedGeneration = deployment.Generation
	// Stamp the sync time so needsSync gates the next Prefect re-check by the
	// resync interval instead of hitting the API on every reconcile.
	now := metav1.Now()
	deployment.Status.LastSyncTime = &now

	r.setCondition(deployment, PrefectDeploymentConditionSynced, metav1.ConditionTrue, "SyncSuccessful", "Deployment successfully synced with Prefect API")
	r.setCondition(deployment, PrefectDeploymentConditionReady, metav1.ConditionTrue, "DeploymentReady", "Deployment is ready and operational")

	if err := r.Status().Update(ctx, deployment); err != nil {
		log.Error(err, "Failed to update deployment status", "deployment", deployment.Name)
		return ctrl.Result{}, err
	}

	log.Info("Successfully synced deployment with Prefect", "deploymentId", prefectDeployment.ID)
	return ctrl.Result{RequeueAfter: utils.JitterResyncInterval(r.resyncInterval(deployment))}, nil
}

// concurrencyLimitClears returns the clears to send in the update. Prefect
// deletes the limit that a concurrency_limit clear finds attached, and
// rewrites it when concurrency_limit is set, shared or not. So when a limit
// other than the deployment's own, the one with ID ownLimitID, is attached
// and the update sets or clears either limit field, the update detaches that
// limit and drops the concurrency_limit clear. Prefect applies
// global_concurrency_limit_id before concurrency_limit, so the detach and a
// new own limit happen in one request.
func concurrencyLimitClears(remote *prefect.Deployment, ownLimitID string, desired *prefect.DeploymentSpec, clears []string) []string {
	detach := prefect.SharesGlobalConcurrencyLimit(remote, ownLimitID) && (desired.ConcurrencyLimit != nil ||
		slices.Contains(clears, prefect.DeploymentFieldConcurrencyLimit) ||
		slices.Contains(clears, prefect.DeploymentFieldGlobalConcurrencyLimit))
	clears = slices.DeleteFunc(clears, func(f string) bool {
		return f == prefect.DeploymentFieldGlobalConcurrencyLimit || (detach && f == prefect.DeploymentFieldConcurrencyLimit)
	})
	if detach {
		clears = append(clears, prefect.DeploymentFieldGlobalConcurrencyLimit)
	}
	return clears
}

// deleteDetachedConcurrencyLimit deletes the deployment's own limit, the one
// with ID ownLimitID, when remote does not have it attached. remote may be
// nil when the deployment no longer exists. A detached own limit keeps the
// name deployment:<id>, so Prefect could not create the deployment's own
// limit again. It records the own limit that remains in
// status.concurrencyLimitId, so a failed delete is retried on the next sync,
// and returns its ID.
func deleteDetachedConcurrencyLimit(ctx context.Context, c *prefect.Client, deployment *prefectiov1.PrefectDeployment, remote *prefect.Deployment, ownLimitID string) (string, error) {
	setOwnLimitID(deployment, ownLimitID)
	if ownLimitID == "" || (remote != nil && remote.GlobalConcurrencyLimit != nil && remote.GlobalConcurrencyLimit.ID == ownLimitID) {
		return ownLimitID, nil
	}
	if err := c.DeleteGlobalConcurrencyLimit(ctx, ownLimitID); err != nil {
		return ownLimitID, fmt.Errorf("deleting the deployment's detached concurrency limit %s: %w", ownLimitID, err)
	}
	setOwnLimitID(deployment, "")
	return "", nil
}

func setOwnLimitID(deployment *prefectiov1.PrefectDeployment, id string) {
	deployment.Status.ConcurrencyLimitId = nil
	if id != "" {
		deployment.Status.ConcurrencyLimitId = &id
	}
}

func (r *PrefectDeploymentReconciler) reconcileSchedules(ctx context.Context, client *prefect.Client, deploymentID string, desired []prefect.DeploymentSchedule) error {
	current, err := client.GetDeployment(ctx, deploymentID)
	if err != nil {
		return fmt.Errorf("get current schedules: %w", err)
	}
	if current == nil {
		return fmt.Errorf("get current schedules: deployment %s: %w", deploymentID, prefect.ErrNotFound)
	}

	desiredBySlug := make(map[string]prefect.DeploymentSchedule, len(desired))
	var toCreate []prefect.DeploymentSchedule
	for _, d := range desired {
		if d.Slug == nil {
			toCreate = append(toCreate, d)
			continue
		}
		desiredBySlug[*d.Slug] = d
	}

	for _, e := range current.Schedules {
		d, ok := desiredBySlug[slugValue(e.Slug)]
		if e.Slug == nil || !ok {
			if err := client.DeleteDeploymentSchedule(ctx, deploymentID, e.ID); err != nil {
				return fmt.Errorf("delete schedule: %w", err)
			}
			continue
		}
		delete(desiredBySlug, *e.Slug)
		d = withScheduleDefaults(d)
		if e.MaxScheduledRuns != nil && d.MaxScheduledRuns == nil {
			// Prefect ignores a null in a schedule update, so clearing the
			// limit means replacing the schedule.
			if err := client.DeleteDeploymentSchedule(ctx, deploymentID, e.ID); err != nil {
				return fmt.Errorf("delete schedule: %w", err)
			}
			toCreate = append(toCreate, d)
			continue
		}
		if scheduleNeedsUpdate(e, d) {
			if err := client.UpdateDeploymentSchedule(ctx, deploymentID, e.ID, prefect.DeploymentScheduleUpdate{
				Schedule:         &d.Schedule,
				Active:           d.Active,
				MaxScheduledRuns: d.MaxScheduledRuns,
				Parameters:       d.Parameters,
			}); err != nil {
				return fmt.Errorf("update schedule: %w", err)
			}
		}
	}

	for _, d := range desiredBySlug {
		toCreate = append(toCreate, d)
	}
	if len(toCreate) > 0 {
		if err := client.CreateDeploymentSchedules(ctx, deploymentID, toCreate); err != nil {
			return fmt.Errorf("create schedules: %w", err)
		}
	}
	return nil
}

func slugValue(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// withScheduleDefaults fills in the values Prefect gives the schedule fields
// that the spec leaves unset, so that removing a field from the spec resets it
// in Prefect. An interval schedule's anchor date stays unset: Prefect defaults
// it to the time the schedule was created, which the spec can't know.
func withScheduleDefaults(s prefect.DeploymentSchedule) prefect.DeploymentSchedule {
	if s.Active == nil {
		s.Active = new(true)
	}
	if s.Parameters == nil {
		s.Parameters = map[string]any{}
	}
	if s.Schedule.Cron != nil && s.Schedule.DayOr == nil {
		s.Schedule.DayOr = new(true)
	}
	// A cron schedule has no timezone by default. Interval and rrule
	// schedules default to UTC.
	if s.Schedule.Timezone == nil && (s.Schedule.Interval != nil || s.Schedule.RRule != nil) {
		s.Schedule.Timezone = new("UTC")
	}
	return s
}

// scheduleNeedsUpdate reports whether a schedule in Prefect differs from the
// desired one, which withScheduleDefaults has filled in.
func scheduleNeedsUpdate(current, desired prefect.DeploymentSchedule) bool {
	c, d := current.Schedule, desired.Schedule
	if d.AnchorDate != nil && (c.AnchorDate == nil || !c.AnchorDate.Equal(*d.AnchorDate)) {
		return true
	}
	return !equalPtr(c.Cron, d.Cron) ||
		!equalRRule(c.RRule, d.RRule) ||
		!equalPtr(c.Interval, d.Interval) ||
		!equalPtr(c.Timezone, d.Timezone) ||
		!equalPtr(c.DayOr, d.DayOr) ||
		!equalPtr(current.Active, desired.Active) ||
		!equalPtr(current.MaxScheduledRuns, desired.MaxScheduledRuns) ||
		!equalParameters(current.Parameters, desired.Parameters)
}

// equalRRule ignores the DTSTART line that Prefect puts before an rrule that
// has none. It is 2020-01-01, or a recent time for a rule that repeats every
// few minutes or seconds.
func equalRRule(current, desired *string) bool {
	if current == nil || desired == nil {
		return current == desired
	}
	dtstart, rule, found := strings.Cut(*current, "\n")
	if found && rule == *desired && !strings.Contains(strings.ToUpper(rule), "DTSTART") &&
		(dtstart == "DTSTART:20200101T000000" || highFrequencyRRule.MatchString(rule)) {
		return true
	}
	return *current == *desired
}

var highFrequencyRRule = regexp.MustCompile(`(?i)FREQ=(MINUTELY|SECONDLY)`)

func equalPtr[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// equalParameters treats no parameters and an empty set as the same.
func equalParameters(a, b map[string]any) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	return reflect.DeepEqual(a, b)
}

// ownConcurrencyLimitID returns the ID of the deployment's own concurrency
// limit, the one Prefect created for spec.deployment.concurrencyLimit, or ""
// when it has none. The ID is in status.concurrencyLimitId. Prefect names
// the limits it creates deployment:<id>, so an attached limit with that name
// counts as the deployment's own when the status has no ID for it:
//
//   - The status was saved before status.concurrencyLimitId existed, and the
//     last sync set concurrencyLimit.
//   - The sync adopted remote, a deployment that already existed in Prefect
//     with the spec's flow and name. Status from another deployment does not
//     apply to it.
//
// A limit that spec.deployment.globalConcurrencyLimit names is not the
// deployment's own.
func ownConcurrencyLimitID(deployment *prefectiov1.PrefectDeployment, remote *prefect.Deployment, adopted bool) string {
	if id := deployment.Status.ConcurrencyLimitId; id != nil && !adopted {
		return *id
	}
	if remote == nil || remote.GlobalConcurrencyLimit == nil || remote.GlobalConcurrencyLimit.Name != "deployment:"+remote.ID {
		return ""
	}
	if global := deployment.Spec.Deployment.GlobalConcurrencyLimit; global != nil && global.Name == remote.GlobalConcurrencyLimit.Name {
		return ""
	}
	if adopted || slices.Contains(deployment.Status.AppliedFields, prefect.DeploymentFieldConcurrencyLimit) {
		return remote.GlobalConcurrencyLimit.ID
	}
	return ""
}

// syncFailed records why a sync failed and returns err so the request is
// retried with backoff.
func (r *PrefectDeploymentReconciler) syncFailed(ctx context.Context, deployment *prefectiov1.PrefectDeployment, reason string, err error) (ctrl.Result, error) {
	r.notSynced(ctx, deployment, reason, err.Error())
	return ctrl.Result{}, err
}

// notSynced records why the deployment is not synced in the Synced condition
// and a Warning event, marks it not ready, and saves the status so both show
// on the resource.
func (r *PrefectDeploymentReconciler) notSynced(ctx context.Context, deployment *prefectiov1.PrefectDeployment, reason, message string) {
	r.setCondition(deployment, PrefectDeploymentConditionSynced, metav1.ConditionFalse, reason, message)
	r.Recorder.Eventf(deployment, nil, corev1.EventTypeWarning, reason, eventActionSync, "%s", message)
	deployment.Status.Ready = false
	if err := r.Status().Update(ctx, deployment); err != nil {
		log.FromContext(ctx).Error(err, "Failed to update deployment status", "deployment", deployment.Name)
	}
}

// setCondition sets a condition on the deployment status
func (r *PrefectDeploymentReconciler) setCondition(deployment *prefectiov1.PrefectDeployment, conditionType string, status metav1.ConditionStatus, reason, message string) {
	condition := metav1.Condition{
		Type:               conditionType,
		Status:             status,
		LastTransitionTime: metav1.Now(),
		Reason:             reason,
		Message:            message,
	}

	meta.SetStatusCondition(&deployment.Status.Conditions, condition)
}

// declaredDeploymentFields lists the clear-tracked spec fields currently set,
// by their CRD JSON names, for status.appliedFields.
func declaredDeploymentFields(spec prefectiov1.PrefectDeploymentSpec) []string {
	var fields []string
	if spec.Deployment.ConcurrencyLimit != nil {
		fields = append(fields, prefect.DeploymentFieldConcurrencyLimit)
	}
	if spec.Deployment.ConcurrencyOptions != nil {
		fields = append(fields, prefect.DeploymentFieldConcurrencyOptions)
	}
	if spec.Deployment.GlobalConcurrencyLimit != nil {
		fields = append(fields, prefect.DeploymentFieldGlobalConcurrencyLimit)
	}
	return fields
}

// handleDeletion deletes the deployment in Prefect, if a sync created it, and
// removes the finalizer.
func (r *PrefectDeploymentReconciler) handleDeletion(ctx context.Context, deployment *prefectiov1.PrefectDeployment) (ctrl.Result, error) {
	var deleteFromPrefect func(context.Context) error
	if id := deployment.Status.Id; id != nil && *id != "" {
		deleteFromPrefect = func(ctx context.Context) error {
			prefectClient, err := r.NewPrefectClient(ctx, &deployment.Spec.Server, deployment.Namespace)
			if err != nil {
				return fmt.Errorf("creating Prefect client: %w", err)
			}
			defer prefectClient.Close()
			remote, err := prefectClient.GetDeployment(ctx, *id)
			if err != nil {
				return fmt.Errorf("reading deployment before deleting it: %w", err)
			}
			ownLimitID := ownConcurrencyLimitID(deployment, remote, false)
			if remote != nil && prefect.SharesGlobalConcurrencyLimit(remote, ownLimitID) {
				if err := prefectClient.DetachGlobalConcurrencyLimit(ctx, *id); err != nil {
					return fmt.Errorf("detaching global concurrency limit before deleting the deployment: %w", err)
				}
			}
			// Prefect deletes the own limit with the deployment only while it
			// is attached.
			if _, err := deleteDetachedConcurrencyLimit(ctx, prefectClient, deployment, remote, ownLimitID); err != nil {
				return err
			}
			return prefectClient.DeleteDeployment(ctx, *id)
		}
	}
	return finalize(ctx, r.Client, r.Recorder, deployment, PrefectDeploymentFinalizer, deleteFromPrefect)
}

// SetupWithManager sets up the controller with the Manager. When a
// PrefectWorkPool gets its Prefect ID, the deployments that use it are
// reconciled, so a deployment waiting for its work pool syncs right away.
func (r *PrefectDeploymentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&prefectiov1.PrefectDeployment{}).
		Watches(&prefectiov1.PrefectWorkPool{},
			handler.EnqueueRequestsFromMapFunc(r.deploymentsUsingWorkPool),
			builder.WithPredicates(workPoolGotPrefectID)).
		Complete(r)
}

// deploymentsUsingWorkPool returns a request for each PrefectDeployment that
// uses workPool. It matches by name in every namespace, because a
// PrefectWorkPool's name is the work pool's name in Prefect.
func (r *PrefectDeploymentReconciler) deploymentsUsingWorkPool(ctx context.Context, workPool client.Object) []reconcile.Request {
	return requestsFor(ctx, r.Client, &prefectiov1.PrefectDeploymentList{}, func(d *prefectiov1.PrefectDeployment) bool {
		return d.Spec.WorkPool.Name == workPool.GetName()
	})
}
