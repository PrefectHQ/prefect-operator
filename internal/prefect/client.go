package prefect

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"syscall"
	"time"

	prefectiov1 "github.com/PrefectHQ/prefect-operator/api/v1"
	"github.com/PrefectHQ/prefect-operator/internal/portforward"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// Client calls the Prefect API.
type Client struct {
	BaseURL string
	// APIKey is sent as a bearer token, unless AuthString is set.
	APIKey string
	// AuthString, "username:password", is sent as HTTP basic authentication.
	AuthString string
	HTTPClient *http.Client
	log        logr.Logger
	// portForward is the kubectl port-forward that BaseURL points to when the
	// operator runs outside the cluster, or nil.
	portForward *portforward.Forward
}

// NewClient creates a new Prefect API client. Its HTTP client does not follow
// redirects: Go would resend the API key to the redirect's URL, which the
// key's allowed API URLs may not include. It also refuses to connect to
// link-local addresses: see refuseLinkLocal.
func NewClient(baseURL, apiKey string, log logr.Logger) *Client {
	return &Client{
		BaseURL: baseURL,
		APIKey:  apiKey,
		HTTPClient: &http.Client{
			Timeout:       30 * time.Second,
			CheckRedirect: refuseRedirect,
			Transport:     transport,
		},
		log: log,
	}
}

// Credentials are what a Client sends to authenticate: see Client.APIKey and
// Client.AuthString. Both may be empty.
type Credentials struct {
	APIKey     string
	AuthString string
}

func newClientWithCredentials(baseURL string, creds Credentials, log logr.Logger) *Client {
	client := NewClient(baseURL, creds.APIKey, log)
	client.AuthString = creds.AuthString
	return client
}

// transport is http.DefaultTransport without connections to the addresses that
// checkAddress refuses, and without a proxy for in-cluster servers.
var transport = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = directInCluster(refuseLinkLocalHost(http.ProxyFromEnvironment))
	t.DialContext = (&net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
		Control:   refuseLinkLocal,
	}).DialContext
	return t
}()

// directInCluster returns an http.Transport Proxy function that returns no
// proxy for in-cluster servers, and calls proxy for other requests. A NO_PROXY
// entry such as ".cluster.local" does not match an in-cluster server's host,
// which ends with a dot.
func directInCluster(proxy func(*http.Request) (*url.URL, error)) func(*http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		if prefectiov1.IsInClusterHost(req.URL.Hostname()) {
			return nil, nil
		}
		return proxy(req)
	}
}

// refuseLinkLocalHost returns an http.Transport Proxy function that returns an
// error for a request whose host is an IP address that checkAddress refuses,
// and calls proxy for other requests. The dialer of a proxied request connects
// to the proxy, so refuseLinkLocal does not check the request's host. Nothing
// checks a host name in a proxied request, because the proxy resolves it.
func refuseLinkLocalHost(proxy func(*http.Request) (*url.URL, error)) func(*http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		if addr, err := netip.ParseAddr(req.URL.Hostname()); err == nil {
			if err := checkAddress(addr); err != nil {
				return nil, err
			}
		}
		return proxy(req)
	}
}

// metadataAddresses are the IPv6 addresses of the AWS and Google Cloud
// instance metadata services. Unlike 169.254.169.254, they are not link-local.
var metadataAddresses = []netip.Addr{
	netip.MustParseAddr("fd00:ec2::254"),
	netip.MustParseAddr("fd20:ce::254"),
}

// checkAddress returns an error if addr is a link-local address, such as
// 169.254.169.254, or one of metadataAddresses. Cloud providers serve instance
// metadata, including credentials, at those addresses, and
// spec.server.remoteApiUrl can name any host.
func checkAddress(addr netip.Addr) error {
	addr = addr.Unmap().WithZone("")
	if addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || slices.Contains(metadataAddresses, addr) {
		return fmt.Errorf("the client does not connect to %s, a link-local or instance metadata address", addr)
	}
	return nil
}

// refuseLinkLocal is a net.Dialer Control function that returns an error for
// the addresses that checkAddress refuses. The dialer calls it with the
// resolved address, so a host name that resolves to one of them is refused too.
func refuseLinkLocal(_, address string, _ syscall.RawConn) error {
	addrPort, err := netip.ParseAddrPort(address)
	if err != nil {
		return err
	}
	return checkAddress(addrPort.Addr())
}

func refuseRedirect(req *http.Request, _ []*http.Request) error {
	return fmt.Errorf("the Prefect API redirected the request to %s, and the client does not follow redirects",
		req.URL.Redacted())
}

// NewClientFromServerReference creates a Client for the server that serverRef
// points to. fallbackNamespace is the namespace of the resource that holds
// serverRef. When the operator runs outside the cluster and serverRef names an
// in-cluster server, it starts a port-forward to that server with kubectl,
// which runs until ctx ends or the Client is closed.
func NewClientFromServerReference(ctx context.Context, kubectl portforward.Kubectl, serverRef *prefectiov1.PrefectServerReference, creds Credentials, fallbackNamespace string, log logr.Logger) (*Client, error) {
	if err := serverRef.ValidateAPIURL(); err != nil {
		return nil, err
	}
	// GetAPIURL prefers RemoteAPIURL over Name, and GetAPIKey checks the API
	// key's allowed URLs against GetAPIURL, so a reference with both must not
	// port-forward to the server that Name names.
	needsPortForwarding := !isRunningInCluster() && serverRef.IsInCluster() && !serverRef.IsRemote()
	if !needsPortForwarding {
		baseURL := serverRef.GetAPIURL(fallbackNamespace)
		log.V(1).Info("Using in-cluster URL", "url", baseURL)
		return newClientWithCredentials(baseURL, creds, log), nil
	}

	// The forward must reach the Service in the namespace that GetAPIURL
	// names, because GetAPIKey checked the API key against that URL.
	namespace := serverRef.ServerNamespace(fallbackNamespace)
	forward, err := kubectl.Start(ctx, namespace, serverRef.Name, 4200)
	if err != nil {
		return nil, err
	}
	baseURL := fmt.Sprintf("http://127.0.0.1:%d/api", forward.LocalPort)
	log.V(1).Info("Using a port-forward", "url", baseURL, "service", serverRef.Name, "namespace", namespace)

	client := newClientWithCredentials(baseURL, creds, log)
	client.portForward = forward
	return client, nil
}

// Close stops the client's port-forward, if it has one. A closed Client
// returns an error from every request that needed the port-forward.
func (c *Client) Close() {
	if c.portForward != nil {
		c.portForward.Close()
	}
}

// checkPortForward returns an error if the client's port-forward has stopped.
// Another process could then listen on the same local port.
func (c *Client) checkPortForward() error {
	if c.portForward == nil {
		return nil
	}
	select {
	case <-c.portForward.Done():
		return fmt.Errorf("the port-forward to the Prefect server at %s has stopped", c.BaseURL)
	default:
		return nil
	}
}

// NewClientFromK8s creates a Client from a PrefectServerReference, reading
// the API key through the Kubernetes client. kubectl is used as in
// NewClientFromServerReference.
func NewClientFromK8s(ctx context.Context, kubectl portforward.Kubectl, serverRef *prefectiov1.PrefectServerReference, k8sClient client.Client, namespace string, log logr.Logger) (*Client, error) {
	// Check the URL first, because GetAPIKey would otherwise report only that
	// the key's annotation does not allow it.
	if err := serverRef.ValidateAPIURL(); err != nil {
		return nil, err
	}
	apiKey, err := serverRef.GetAPIKey(ctx, k8sClient, namespace)
	if err != nil {
		return nil, fmt.Errorf("failed to get API key: %w", err)
	}
	authString, err := serverRef.GetAuthString(ctx, k8sClient, namespace)
	if err != nil {
		return nil, fmt.Errorf("failed to get auth string: %w", err)
	}

	// Create client using the existing factory function, passing the namespace as fallback
	return NewClientFromServerReference(ctx, kubectl, serverRef, Credentials{APIKey: apiKey, AuthString: authString}, namespace, log)
}

// ClientFactory returns a Client for the Prefect server that serverRef
// points to. namespace is the namespace of the resource that holds serverRef.
type ClientFactory func(ctx context.Context, serverRef *prefectiov1.PrefectServerReference, namespace string) (*Client, error)

// UncachedObjects returns the kinds that a ClientFactory's Kubernetes client
// must read from the API server instead of its cache. Pass it as
// client.CacheOptions.DisableFor. The operator has get on Secrets but not
// list or watch, so a cached Secret read would start an informer that the API
// server refuses, and the read would block until its context ends.
func UncachedObjects() []client.Object {
	return []client.Object{&corev1.Secret{}}
}

// NewClientFactory returns a ClientFactory that reads API keys through
// k8sClient and logs with the logger in the context. k8sClient must not cache
// the kinds in UncachedObjects. Outside the cluster, port-forwards run with
// kubectl, which must name the context that k8sClient connects to.
func NewClientFactory(k8sClient client.Client, kubectl portforward.Kubectl) ClientFactory {
	return func(ctx context.Context, serverRef *prefectiov1.PrefectServerReference, namespace string) (*Client, error) {
		return NewClientFromK8s(ctx, kubectl, serverRef, k8sClient, namespace, log.FromContext(ctx))
	}
}

// DeploymentSpec represents the request payload for creating/updating deployments
type DeploymentSpec struct {
	Name                     string               `json:"name"`
	FlowID                   string               `json:"flow_id"`
	Description              *string              `json:"description,omitempty"`
	Version                  *string              `json:"version,omitempty"`
	Tags                     []string             `json:"tags,omitempty"`
	Parameters               map[string]any       `json:"parameters,omitempty"`
	JobVariables             map[string]any       `json:"job_variables,omitempty"`
	WorkQueueName            *string              `json:"work_queue_name,omitempty"`
	WorkPoolName             *string              `json:"work_pool_name,omitempty"`
	Paused                   *bool                `json:"paused,omitempty"`
	Schedules                []DeploymentSchedule `json:"schedules,omitempty"`
	ConcurrencyLimit         *int                 `json:"concurrency_limit,omitempty"`
	ConcurrencyOptions       *ConcurrencyOptions  `json:"concurrency_options,omitempty"`
	GlobalConcurrencyLimitID *string              `json:"global_concurrency_limit_id,omitempty"`
	Entrypoint               *string              `json:"entrypoint,omitempty"`
	Path                     *string              `json:"path,omitempty"`
	PullSteps                []map[string]any     `json:"pull_steps,omitempty"`
	ParameterOpenAPISchema   map[string]any       `json:"parameter_openapi_schema,omitempty"`
	EnforceParameterSchema   *bool                `json:"enforce_parameter_schema,omitempty"`
}

// Deployment represents a Prefect deployment
type Deployment struct {
	ID                     string                  `json:"id"`
	Created                time.Time               `json:"created"`
	Updated                time.Time               `json:"updated"`
	Name                   string                  `json:"name"`
	Version                *string                 `json:"version"`
	Description            *string                 `json:"description"`
	FlowID                 string                  `json:"flow_id"`
	Paused                 bool                    `json:"paused"`
	Tags                   []string                `json:"tags"`
	Parameters             map[string]any          `json:"parameters"`
	JobVariables           map[string]any          `json:"job_variables"`
	WorkQueueName          *string                 `json:"work_queue_name"`
	WorkPoolName           *string                 `json:"work_pool_name"`
	Status                 string                  `json:"status"`
	Schedules              []DeploymentSchedule    `json:"schedules"`
	ConcurrencyLimit       *int                    `json:"concurrency_limit"`
	ConcurrencyOptions     *ConcurrencyOptions     `json:"concurrency_options"`
	GlobalConcurrencyLimit *GlobalConcurrencyLimit `json:"global_concurrency_limit,omitempty"`
	Entrypoint             *string                 `json:"entrypoint"`
	Path                   *string                 `json:"path"`
	PullSteps              []map[string]any        `json:"pull_steps"`
	ParameterOpenAPISchema map[string]any          `json:"parameter_openapi_schema"`
	EnforceParameterSchema bool                    `json:"enforce_parameter_schema"`
}

type ConcurrencyOptions struct {
	CollisionStrategy  string `json:"collision_strategy"`
	GracePeriodSeconds *int   `json:"grace_period_seconds,omitempty"`
}

// GlobalConcurrencyLimit is a global concurrency limit as Prefect returns it.
// A deployment's response carries its live limit in this form; the deprecated
// top-level concurrency_limit response field is always null.
type GlobalConcurrencyLimit struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Limit int    `json:"limit"`
}

// Schedule represents a Prefect deployment schedule.
// Supports interval, cron, and rrule schedule types.
// Exactly one of Interval, Cron, or RRule should be specified.
type Schedule struct {
	ID string `json:"id,omitempty"`

	// === INTERVAL SCHEDULE FIELDS ===
	// Maps to: IntervalSchedule schema in Prefect API
	Interval   *float64   `json:"interval,omitempty"`    // seconds (required for interval)
	AnchorDate *time.Time `json:"anchor_date,omitempty"` // anchor date for interval schedules

	// === CRON SCHEDULE FIELDS ===
	// Maps to: CronSchedule schema in Prefect API
	Cron  *string `json:"cron,omitempty"`   // cron expression (required for cron)
	DayOr *bool   `json:"day_or,omitempty"` // day/day_of_week connection logic

	// === RRULE SCHEDULE FIELDS ===
	// Maps to: RRuleSchedule schema in Prefect API
	RRule *string `json:"rrule,omitempty"` // RFC 5545 RRULE string (required for rrule)

	// === COMMON FIELDS ===
	// Shared across all schedule types
	Timezone         *string `json:"timezone,omitempty"`
	Active           *bool   `json:"active,omitempty"`
	MaxScheduledRuns *int    `json:"max_scheduled_runs,omitempty"`
}

// DeploymentSchedule represents a deployment schedule in the Prefect API.
// This matches the DeploymentScheduleCreate schema which wraps the schedule object.
type DeploymentSchedule struct {
	ID   string  `json:"id,omitempty"`
	Slug *string `json:"slug,omitempty"`

	// Schedule contains the actual schedule configuration (interval, cron, or rrule)
	Schedule Schedule `json:"schedule"`

	// Active indicates if the schedule is active
	Active *bool `json:"active,omitempty"`

	// MaxScheduledRuns limits the number of scheduled runs
	MaxScheduledRuns *int `json:"max_scheduled_runs,omitempty"`

	// MaxActiveRuns limits the number of active runs
	MaxActiveRuns *int `json:"max_active_runs,omitempty"`

	// Catchup indicates if the worker should catch up on late runs
	Catchup *bool `json:"catchup,omitempty"`

	// Parameters are schedule-specific parameters
	Parameters map[string]any `json:"parameters,omitempty"`
}

// FlowSpec represents the request payload for creating flows
type FlowSpec struct {
	Name   string            `json:"name"`
	Tags   []string          `json:"tags,omitempty"`
	Labels map[string]string `json:"labels,omitempty"`
}

// Flow represents a Prefect flow
type Flow struct {
	ID      string            `json:"id"`
	Created time.Time         `json:"created"`
	Updated time.Time         `json:"updated"`
	Name    string            `json:"name"`
	Tags    []string          `json:"tags"`
	Labels  map[string]string `json:"labels"`
}

type WorkPoolSpec struct {
	Name             string         `json:"name,omitempty"`
	Description      *string        `json:"description,omitempty"`
	Type             string         `json:"type,omitempty"`
	BaseJobTemplate  map[string]any `json:"base_job_template,omitempty"`
	IsPaused         *bool          `json:"is_paused,omitempty"`
	ConcurrencyLimit *int           `json:"concurrency_limit,omitempty"`
	// StorageConfiguration map[string]interface{} `json:"storage_configuration,omitempty"`
}

type WorkPool struct {
	ID               string         `json:"id"`
	Created          time.Time      `json:"created"`
	Updated          time.Time      `json:"updated"`
	Name             string         `json:"name"`
	Type             string         `json:"type"`
	Description      *string        `json:"description"`
	BaseJobTemplate  map[string]any `json:"base_job_template"`
	IsPaused         bool           `json:"is_paused"`
	ConcurrencyLimit *int           `json:"concurrency_limit"`
	Status           string         `json:"status"`
	DefaultQueueID   *string        `json:"default_queue_id"`
	// StorageConfiguration map[string]interface{} `json:"storage_configuration,omitempty"`
}

// CreateOrUpdateDeployment creates or updates a deployment using the Prefect API
func (c *Client) CreateOrUpdateDeployment(ctx context.Context, deployment *DeploymentSpec) (*Deployment, error) {
	var result Deployment
	if err := c.do(ctx, http.MethodPost, c.endpoint("/deployments/"), deployment, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// GetDeployment retrieves a deployment by ID. It returns (nil, nil) when the
// deployment does not exist.
func (c *Client) GetDeployment(ctx context.Context, id string) (*Deployment, error) {
	return getObject[Deployment](ctx, c, c.endpoint("/deployments/%s", id))
}

// anyOf returns a Prefect filter criterion that matches any of values.
func anyOf(values ...string) map[string]any {
	return map[string]any{"any_": values}
}

// GetDeploymentByName retrieves the deployment with the given name of the
// flow with ID flowID. Prefect allows one deployment per flow and name. It
// returns (nil, nil) when there is none.
func (c *Client) GetDeploymentByName(ctx context.Context, name, flowID string) (*Deployment, error) {
	filter := map[string]any{
		"flows":       map[string]any{"id": anyOf(flowID)},
		"deployments": map[string]any{keyName: anyOf(name)},
		"limit":       1,
	}
	var results []Deployment
	if err := c.do(ctx, http.MethodPost, c.endpoint("/deployments/filter"), filter, &results); err != nil {
		return nil, err
	}
	if len(results) == 0 {
		return nil, nil
	}
	return &results[0], nil
}

// DeploymentFieldConcurrencyLimit is the CRD JSON name of the concurrency
// limit, used in clearFields and status.appliedFields.
const DeploymentFieldConcurrencyLimit = "concurrencyLimit"

// DeploymentFieldConcurrencyOptions is the CRD JSON name of the concurrency
// options, used in clearFields and status.appliedFields.
const DeploymentFieldConcurrencyOptions = "concurrencyOptions"

// DeploymentFieldGlobalConcurrencyLimit is the CRD JSON name of the global
// concurrency limit, used in status.appliedFields. In clearFields it detaches
// the attached limit without deleting it.
const DeploymentFieldGlobalConcurrencyLimit = "globalConcurrencyLimit"

// SharesGlobalConcurrencyLimit reports whether the deployment has a global
// concurrency limit attached other than its own limit, the one with ID
// ownLimitID. An empty ownLimitID means the deployment has no own limit, so
// any attached limit is shared.
func SharesGlobalConcurrencyLimit(d *Deployment, ownLimitID string) bool {
	return d.GlobalConcurrencyLimit != nil && (ownLimitID == "" || d.GlobalConcurrencyLimit.ID != ownLimitID)
}

// DetachGlobalConcurrencyLimit detaches a deployment from its global
// concurrency limit without deleting the limit. Prefect deletes the limit
// attached to a deployment together with the deployment, and replaces the
// limit of an attached deployment when a concurrency limit is set on it.
func (c *Client) DetachGlobalConcurrencyLimit(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodPatch, c.endpoint("/deployments/%s", id), map[string]any{"global_concurrency_limit_id": nil}, nil)
}

// UpdateDeployment updates an existing deployment. Updates apply with
// exclude_unset semantics, so clearing a field needs its explicit null —
// clearFields names the fields to reset.
func (c *Client) UpdateDeployment(ctx context.Context, id string, deployment *DeploymentSpec, clearFields []string) (*Deployment, error) {
	raw, err := json.Marshal(deployment)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal deployment updates: %w", err)
	}
	var updateBody map[string]any
	if err := json.Unmarshal(raw, &updateBody); err != nil {
		return nil, fmt.Errorf("failed to prepare deployment update body: %w", err)
	}
	delete(updateBody, "name")
	delete(updateBody, "flow_id")
	for _, f := range clearFields {
		switch f {
		case DeploymentFieldConcurrencyLimit:
			updateBody["concurrency_limit"] = nil
		case DeploymentFieldConcurrencyOptions:
			updateBody["concurrency_options"] = nil
		case DeploymentFieldGlobalConcurrencyLimit:
			updateBody["global_concurrency_limit_id"] = nil
		}
	}

	reqURL := c.endpoint("/deployments/%s", id)
	var result Deployment
	if err := c.do(ctx, http.MethodPatch, reqURL, updateBody, &result); err != nil {
		return nil, err
	}
	// Prefect answers the PATCH with 204 and no body, so read the deployment back.
	if result.ID == "" {
		if err := c.do(ctx, http.MethodGet, reqURL, nil, &result); err != nil {
			return nil, err
		}
	}
	return &result, nil
}

// GetGlobalConcurrencyLimit retrieves a global concurrency limit by name. It
// returns (nil, nil) when the limit does not exist.
func (c *Client) GetGlobalConcurrencyLimit(ctx context.Context, name string) (*GlobalConcurrencyLimit, error) {
	return getObject[GlobalConcurrencyLimit](ctx, c, c.endpoint("/v2/concurrency_limits/%s", name))
}

// DeleteGlobalConcurrencyLimit deletes a global concurrency limit by ID. A
// limit that does not exist is not an error.
func (c *Client) DeleteGlobalConcurrencyLimit(ctx context.Context, id string) error {
	return c.deleteObject(ctx, c.endpoint("/v2/concurrency_limits/%s", id))
}

// DeleteDeployment deletes a deployment by ID
func (c *Client) DeleteDeployment(ctx context.Context, id string) error {
	return c.deleteObject(ctx, c.endpoint("/deployments/%s", id))
}

type DeploymentScheduleUpdate struct {
	Schedule         *Schedule `json:"schedule,omitempty"`
	Active           *bool     `json:"active,omitempty"`
	MaxScheduledRuns *int      `json:"max_scheduled_runs,omitempty"`
	// An empty, non-nil Parameters is sent as {} to clear the schedule's
	// parameters; a nil one is left out.
	Parameters map[string]any `json:"parameters,omitzero"`
}

// CreateDeploymentSchedules adds schedules to a deployment
func (c *Client) CreateDeploymentSchedules(ctx context.Context, deploymentID string, schedules []DeploymentSchedule) error {
	return c.do(ctx, http.MethodPost, c.endpoint("/deployments/%s/schedules", deploymentID), schedules, nil)
}

// UpdateDeploymentSchedule updates one of a deployment's schedules
func (c *Client) UpdateDeploymentSchedule(ctx context.Context, deploymentID, scheduleID string, update DeploymentScheduleUpdate) error {
	return c.do(ctx, http.MethodPatch, c.endpoint("/deployments/%s/schedules/%s", deploymentID, scheduleID), update, nil)
}

// DeleteDeploymentSchedule deletes one of a deployment's schedules
func (c *Client) DeleteDeploymentSchedule(ctx context.Context, deploymentID, scheduleID string) error {
	return c.deleteObject(ctx, c.endpoint("/deployments/%s/schedules/%s", deploymentID, scheduleID))
}

// CreateOrGetFlow creates a new flow or returns an existing one with the same name
func (c *Client) CreateOrGetFlow(ctx context.Context, flow *FlowSpec) (*Flow, error) {
	existingFlow, err := c.GetFlowByName(ctx, flow.Name)
	if err != nil {
		return nil, fmt.Errorf("failed to check for existing flow: %w", err)
	}
	if existingFlow != nil {
		return existingFlow, nil
	}

	var result Flow
	if err := c.do(ctx, http.MethodPost, c.endpoint("/flows/"), flow, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// GetFlowByName retrieves a flow by name. It returns (nil, nil) when the flow
// does not exist.
func (c *Client) GetFlowByName(ctx context.Context, name string) (*Flow, error) {
	return getObject[Flow](ctx, c, c.endpoint("/flows/name/%s", name))
}

// GetWorkPool retrieves a work pool by name. It returns (nil, nil) when the
// pool does not exist.
func (c *Client) GetWorkPool(ctx context.Context, name string) (*WorkPool, error) {
	return getObject[WorkPool](ctx, c, c.endpoint("/work_pools/%s", name))
}

// CreateWorkPool creates a work pool
func (c *Client) CreateWorkPool(ctx context.Context, workPool *WorkPoolSpec) (*WorkPool, error) {
	var result WorkPool
	if err := c.do(ctx, http.MethodPost, c.endpoint("/work_pools/"), workPool, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

// UpdateWorkPool updates an existing work pool
func (c *Client) UpdateWorkPool(ctx context.Context, name string, workPool *WorkPoolSpec) error {
	return c.do(ctx, http.MethodPatch, c.endpoint("/work_pools/%s", name), workPool, nil)
}

// DeleteWorkPool deletes a work pool by name
func (c *Client) DeleteWorkPool(ctx context.Context, name string) error {
	return c.deleteObject(ctx, c.endpoint("/work_pools/%s", name))
}

// isRunningInCluster checks if the operator is running in-cluster
func isRunningInCluster() bool {
	_, err := rest.InClusterConfig()
	return err == nil
}

type WorkerMetadata struct {
	Type                   string         `json:"type"`
	Description            string         `json:"description"`
	DisplayName            string         `json:"display_name"`
	DocumentationURL       string         `json:"documentation_url"`
	InstallCommand         string         `json:"install_command"`
	IsBeta                 bool           `json:"is_beta"`
	LogoURL                string         `json:"logo_url"`
	DefaultBaseJobTemplate map[string]any `json:"default_base_job_configuration"`
}

// GetWorkerMetadata retrieves aggregate metadata for all worker types. It
// returns (nil, nil) when the server has no worker metadata route.
func (c *Client) GetWorkerMetadata(ctx context.Context) (map[string]WorkerMetadata, error) {
	// The response is keyed by collection, then by worker type.
	result, err := getObject[map[string]map[string]WorkerMetadata](ctx, c,
		c.endpoint("/collections/views/aggregate-worker-metadata"))
	if result == nil || err != nil {
		return nil, err
	}

	metadata := map[string]WorkerMetadata{}
	for _, integration := range *result {
		maps.Copy(metadata, integration)
	}
	return metadata, nil
}
