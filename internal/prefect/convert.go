package prefect

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	prefectiov1 "github.com/PrefectHQ/prefect-operator/api/v1"
	jsonpatch "github.com/evanphx/json-patch"
)

// ConvertToDeploymentSpec converts a K8s PrefectDeployment to a Prefect API DeploymentSpec
func ConvertToDeploymentSpec(k8sDeployment *prefectiov1.PrefectDeployment, flowID string) (*DeploymentSpec, error) {
	spec := &DeploymentSpec{
		Name:   k8sDeployment.Name,
		FlowID: flowID,
	}

	deployment := k8sDeployment.Spec.Deployment

	// Basic fields
	spec.Description = deployment.Description
	spec.Tags = deployment.Tags
	spec.Paused = deployment.Paused
	spec.ConcurrencyLimit = deployment.ConcurrencyLimit
	if options := deployment.ConcurrencyOptions; options != nil {
		spec.ConcurrencyOptions = &ConcurrencyOptions{
			CollisionStrategy:  options.CollisionStrategy,
			GracePeriodSeconds: options.GracePeriodSeconds,
		}
	}
	spec.Entrypoint = &deployment.Entrypoint
	spec.Path = deployment.Path

	// Version info
	if deployment.VersionInfo != nil {
		spec.Version = deployment.VersionInfo.Version
	}

	// Work pool/queue configuration
	spec.WorkPoolName = &k8sDeployment.Spec.WorkPool.Name
	if k8sDeployment.Spec.WorkPool.WorkQueue != nil {
		spec.WorkQueueName = k8sDeployment.Spec.WorkPool.WorkQueue
	}

	// Parameters
	if deployment.Parameters != nil {
		var params map[string]any
		if err := json.Unmarshal(deployment.Parameters.Raw, &params); err != nil {
			return nil, fmt.Errorf("failed to unmarshal parameters: %w", err)
		}
		spec.Parameters = params
	}

	// Job variables
	if deployment.JobVariables != nil {
		var jobVars map[string]any
		if err := json.Unmarshal(deployment.JobVariables.Raw, &jobVars); err != nil {
			return nil, fmt.Errorf("failed to unmarshal job variables: %w", err)
		}
		spec.JobVariables = jobVars
	}

	// Parameter OpenAPI schema
	if deployment.ParameterOpenApiSchema != nil {
		var schema map[string]any
		if err := json.Unmarshal(deployment.ParameterOpenApiSchema.Raw, &schema); err != nil {
			return nil, fmt.Errorf("failed to unmarshal parameter schema: %w", err)
		}
		spec.ParameterOpenAPISchema = schema
	}

	// Enforce parameter schema
	spec.EnforceParameterSchema = deployment.EnforceParameterSchema

	// Pull steps
	if deployment.PullSteps != nil {
		pullSteps := make([]map[string]any, len(deployment.PullSteps))
		for i, step := range deployment.PullSteps {
			var stepMap map[string]any
			if err := json.Unmarshal(step.Raw, &stepMap); err != nil {
				return nil, fmt.Errorf("failed to unmarshal pull step %d: %w", i, err)
			}
			pullSteps[i] = stepMap
		}
		spec.PullSteps = pullSteps
	}

	// Schedules - support interval, cron, and rrule schedules
	if deployment.Schedules != nil {
		schedules := make([]DeploymentSchedule, len(deployment.Schedules))
		for i, k8sSchedule := range deployment.Schedules {
			// Validate that exactly one schedule type is specified
			scheduleTypes := []bool{
				k8sSchedule.Interval != nil,
				k8sSchedule.Cron != nil,
				k8sSchedule.RRule != nil,
			}
			activeTypes := 0
			for _, isActive := range scheduleTypes {
				if isActive {
					activeTypes++
				}
			}
			if activeTypes != 1 {
				return nil, fmt.Errorf("schedule %d (%s): exactly one of interval, cron, or rrule must be specified", i, k8sSchedule.Slug)
			}

			// Create the inner schedule object with type-specific fields
			schedule := Schedule{
				// Note: Common fields like Active, MaxScheduledRuns go on the outer DeploymentSchedule
				Timezone: k8sSchedule.Timezone,
			}

			// Handle interval schedule fields
			if k8sSchedule.Interval != nil {
				interval := float64(*k8sSchedule.Interval)
				schedule.Interval = &interval
				// Parse anchor date if provided for interval schedules
				if k8sSchedule.AnchorDate != nil {
					anchorDate, err := time.Parse(time.RFC3339, *k8sSchedule.AnchorDate)
					if err != nil {
						return nil, fmt.Errorf("failed to parse anchor_date for interval schedule %d (%s): %w", i, k8sSchedule.Slug, err)
					}
					schedule.AnchorDate = &anchorDate
				}
			}

			// Handle cron schedule fields
			if k8sSchedule.Cron != nil {
				schedule.Cron = k8sSchedule.Cron
				schedule.DayOr = k8sSchedule.DayOr
			}

			// Handle rrule schedule fields
			if k8sSchedule.RRule != nil {
				schedule.RRule = k8sSchedule.RRule
			}

			// Create the deployment schedule wrapper
			deploymentSchedule := DeploymentSchedule{
				Slug:             &k8sSchedule.Slug,
				Schedule:         schedule,
				Active:           k8sSchedule.Active,
				MaxScheduledRuns: k8sSchedule.MaxScheduledRuns,
			}

			if k8sSchedule.Parameters != nil {
				var parameters map[string]any
				if err := json.Unmarshal(k8sSchedule.Parameters.Raw, &parameters); err != nil {
					return nil, fmt.Errorf("failed to unmarshal schedule parameter overrides: %w", err)
				}
				deploymentSchedule.Parameters = parameters
			}

			schedules[i] = deploymentSchedule
		}
		spec.Schedules = schedules
	}

	return spec, nil
}

// UpdateDeploymentStatus updates the K8s PrefectDeployment status from a Prefect API Deployment
func UpdateDeploymentStatus(k8sDeployment *prefectiov1.PrefectDeployment, prefectDeployment *Deployment) {
	k8sDeployment.Status.Id = &prefectDeployment.ID
	k8sDeployment.Status.FlowId = &prefectDeployment.FlowID
	// Set Ready=true when we successfully sync to Prefect API, regardless of Prefect's internal status
	k8sDeployment.Status.Ready = true
}

// GetFlowIDFromDeployment extracts or generates a flow ID for the deployment
func GetFlowIDFromDeployment(ctx context.Context, client *Client, k8sDeployment *prefectiov1.PrefectDeployment) (string, error) {
	entryPoint := k8sDeployment.Spec.Deployment.Entrypoint

	_, after, ok := strings.Cut(entryPoint, ":")
	if !ok {
		return "", fmt.Errorf("invalid entrypoint format (missing ':'): %s", entryPoint)
	}

	flowName := after
	if k8sDeployment.Spec.Deployment.FlowName != nil && *k8sDeployment.Spec.Deployment.FlowName != "" {
		flowName = *k8sDeployment.Spec.Deployment.FlowName
	}

	flowSpec := &FlowSpec{
		Name:   flowName,
		Tags:   k8sDeployment.Spec.Deployment.Tags,
		Labels: k8sDeployment.Spec.Deployment.Labels,
	}
	flow, err := client.CreateOrGetFlow(ctx, flowSpec)
	if err != nil {
		return "", fmt.Errorf("failed to create or get flow: %w", err)
	}
	return flow.ID, nil
}

// GetGlobalConcurrencyLimitID returns the ID of the existing global concurrency
// limit with the given name, which Prefect's deployment API takes instead of a
// name.
func GetGlobalConcurrencyLimitID(ctx context.Context, client *Client, name string) (string, error) {
	limit, err := client.GetGlobalConcurrencyLimit(ctx, name)
	if err != nil {
		return "", fmt.Errorf("failed to get global concurrency limit %q: %w", name, err)
	}
	if limit == nil {
		return "", fmt.Errorf("global concurrency limit %q does not exist in Prefect", name)
	}
	return limit.ID, nil
}

// ConvertToWorkPoolSpec converts a K8s PrefectWorkPool to a Prefect API WorkPool
func ConvertToWorkPoolUpdateSpec(ctx context.Context, k8sWorkPool *prefectiov1.PrefectWorkPool, baseJobTemplate []byte, client *Client) (*WorkPoolSpec, error) {
	return convertToWorkPoolSpec(ctx, k8sWorkPool, baseJobTemplate, client, true)
}

func ConvertToWorkPoolSpec(ctx context.Context, k8sWorkPool *prefectiov1.PrefectWorkPool, baseJobTemplate []byte, client *Client) (*WorkPoolSpec, error) {
	return convertToWorkPoolSpec(ctx, k8sWorkPool, baseJobTemplate, client, false)
}

func convertToWorkPoolSpec(ctx context.Context, k8sWorkPool *prefectiov1.PrefectWorkPool, baseJobTemplate []byte, client *Client, update bool) (*WorkPoolSpec, error) {
	spec := &WorkPoolSpec{}

	workPool := k8sWorkPool.Spec

	if !update {
		spec.Name = k8sWorkPool.Name
		spec.Type = workPool.Type
	}

	if baseJobTemplate == nil {
		// if no template was passed, try to source it from the workpool spec
		if workPool.BaseJobTemplate != nil && workPool.BaseJobTemplate.Value != nil {
			baseJobTemplate = workPool.BaseJobTemplate.Value.Raw
		} else {
			// if no template was specified, retrieve the default template
			metadata, err := client.GetWorkerMetadata(ctx)

			if err != nil {
				return nil, fmt.Errorf("failed to retrieve worker metadata: %w", err)
			}

			workPoolType := "kubernetes"

			if workPool.Type != "" {
				workPoolType = workPool.Type
			}

			worker, exists := metadata[workPoolType]

			if !exists {
				return nil, fmt.Errorf("worker type not found in worker metadata: %s", workPool.Type)
			}

			baseJobTemplate, err = json.Marshal(worker.DefaultBaseJobTemplate)
			if err != nil {
				return nil, fmt.Errorf("failed to unmarshal base job template: %w", err)
			}
		}
	}

	if workPool.BaseJobTemplate != nil && workPool.BaseJobTemplate.Patches != nil {
		patchSource, err := json.Marshal(workPool.BaseJobTemplate.Patches)
		if err != nil {
			return nil, fmt.Errorf("can't marshal job template patches: %w", err)
		}

		patch, err := jsonpatch.DecodePatch(patchSource)
		if err != nil {
			return nil, fmt.Errorf("can't decode RFC6902 patch: %s", err)
		}

		baseJobTemplate, err = patch.Apply(baseJobTemplate)
		if err != nil {
			return nil, fmt.Errorf("job template patch failed: %w", err)
		}
	}

	if err := json.Unmarshal(baseJobTemplate, &spec.BaseJobTemplate); err != nil {
		return nil, fmt.Errorf("failed to marshal patched job template: %w", err)
	}

	return spec, nil
}

// WorkPoolStatusReady is the Prefect API status string indicating a work pool is ready.
const WorkPoolStatusReady = "READY"

// UpdateDeploymentStatus updates the K8s PrefectDeployment status from a Prefect API Deployment
func UpdateWorkPoolStatus(k8sWorkPool *prefectiov1.PrefectWorkPool, prefectWorkPool *WorkPool) {
	k8sWorkPool.Status.Id = &prefectWorkPool.ID
	k8sWorkPool.Status.Ready = prefectWorkPool.Status == WorkPoolStatusReady
}
