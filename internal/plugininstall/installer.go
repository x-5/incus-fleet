// Package plugininstall implements checkpointed, resumable plugin installs on
// top of the fleet host-task lease and event model. It never executes plugin
// code: each step composes existing fleet primitives (image, volume, instance,
// ops, config, health probe, wiring).
package plugininstall

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mickeyzzc/incus-fleet/internal/auth"
	"github.com/mickeyzzc/incus-fleet/internal/clusters"
	"github.com/mickeyzzc/incus-fleet/internal/instances"
	"github.com/mickeyzzc/incus-fleet/internal/plugin"
	"github.com/mickeyzzc/incus-fleet/internal/store"
	"github.com/mickeyzzc/incus-fleet/internal/taskrunner"
)

// TaskType is the durable host-task type used for plugin installs.
const TaskType = "plugin.install"

// Install steps are ordered 1-10 to match the plugin specification. Rollback
// runs in reverse from 9 down to 3.
var stepNames = []string{
	"validate", "placement", "image", "data_disk", "format_mount",
	"create_instance", "inject_config", "health", "activate_wiring", "publish",
}

var (
	// ErrCanceled is returned when an install observes a cancellation checkpoint.
	ErrCanceled = errors.New("plugininstall: install canceled")
	// ErrInvalidRequest marks a plan that cannot be installed.
	ErrInvalidRequest = errors.New("plugininstall: invalid request")
)

// InstanceOps is the subset of the instance service an install needs.
type InstanceOps interface {
	Create(ctx context.Context, clusterName string, req instances.CreateRequest) (instances.Detail, error)
	Delete(ctx context.Context, clusterName, name string, force, deleteVolumes bool) error
	Get(clusterName, name string) (instances.Detail, error)
	RunOps(ctx context.Context, clusterName, name string, req instances.OpsRequest) (instances.OpsResult, error)
	UploadFile(clusterName, name, filePath string, content []byte) error
	CreateVolume(clusterName, pool string, req instances.VolumeRequest) error
	DeleteVolume(clusterName, pool, name string) error
	MkdirDir(clusterName, name, dir string) error
	AttachDevice(ctx context.Context, clusterName, name string, req instances.DeviceRequest) (instances.Detail, error)
}

// ClusterLister chooses a placement for an install.
type ClusterLister interface{ List() []clusters.Summary }

// ImageResolver maps a manifest image alias to a cluster fingerprint.
type ImageResolver interface {
	Resolve(ctx context.Context, cluster, ref string) (string, error)
}

// ImageImporter is an optional capability of an ImageResolver: when an alias
// is missing locally it can be copied in from another fleet cluster.
type ImageImporter interface {
	Import(ctx context.Context, cluster, ref string) (string, error)
}

// ImageCopier distributes an image from one fleet cluster to another.
type ImageCopier interface {
	CopyImageTo(ctx context.Context, clusterName, fingerprint, targetCluster, alias string) error
}

// TokenCreator issues the scoped plugin credential on publish.
type TokenCreator interface {
	CreateAPIToken(ctx context.Context, req auth.CreateTokenRequest) (*auth.APIToken, string, error)
}

// Request is the durable install plan stored in HostTask.Plan. It contains no
// secrets: the signing key and one-time token secret stay out of the database.
type Request struct {
	PluginID       string            `json:"id"`
	Name           string            `json:"name,omitempty"`
	Manifest       plugin.Manifest   `json:"manifest"`
	Cluster        string            `json:"cluster,omitempty"`
	Member         string            `json:"member,omitempty"`
	Instance       string            `json:"instance,omitempty"`
	ConnectOnly    bool              `json:"connect_only,omitempty"`
	Image          string            `json:"image,omitempty"`
	Network        string            `json:"network,omitempty"`
	CPU            string            `json:"cpu,omitempty"`
	Memory         string            `json:"memory,omitempty"`
	Disk           string            `json:"disk,omitempty"`
	Upstream       string            `json:"upstream,omitempty"`
	TemplateValues map[string]string `json:"templates,omitempty"`
	DataDiskGB     int               `json:"data_disk_gb,omitempty"`
	Filesystem     string            `json:"filesystem,omitempty"`
	MountPoint     string            `json:"mount_point,omitempty"`
	StoragePool    string            `json:"storage_pool,omitempty"`
	// LANAccess asks the installer to expose the service on a host address so
	// clients outside the Incus bridge (the host LAN) can reach it.
	LANAccess              bool              `json:"lan_access,omitempty"`
	LANListenIP            string            `json:"lan_listen_ip,omitempty"`
	LANPort                int               `json:"lan_port,omitempty"`
	Approvals              []string          `json:"approvals,omitempty"`
	Defaults               map[string]string `json:"defaults,omitempty"`
	HealthDelayMS          int               `json:"health_delay_ms,omitempty"`
	HealthIntervalMS       int               `json:"health_interval_ms,omitempty"`
	HealthFailureThreshold int               `json:"health_failure_threshold,omitempty"`
	ManifestSignature      string            `json:"manifest_signature,omitempty"`
	// SignedManifestBytes is the exact byte slice the signature covers. It is
	// non-empty only for signed community packages.
	SignedManifestBytes []byte `json:"manifest_bytes,omitempty"`
}

type checkpoint struct {
	Step            int      `json:"step"`
	Cluster         string   `json:"cluster,omitempty"`
	Member          string   `json:"member,omitempty"`
	Instance        string   `json:"instance,omitempty"`
	Image           string   `json:"image,omitempty"`
	Volume          string   `json:"volume,omitempty"`
	StoragePool     string   `json:"storage_pool,omitempty"`
	Upstream        string   `json:"upstream,omitempty"`
	WiringActivated []string `json:"wiring_activated,omitempty"`
}

// Config supplies the installer dependencies.
type Config struct {
	Store      *store.SQLStore
	Instances  InstanceOps
	Clusters   ClusterLister
	Images     ImageResolver
	Auth       TokenCreator
	Registry   *plugin.Registry
	SigningKey []byte
	// WebhookSecret signs fleet-to-plugin event deliveries. It is independent
	// of the manifest signing key; an ephemeral random value is generated when
	// the operator has not configured one.
	WebhookSecret []byte
	// Sleep is injectable so tests do not depend on wall-clock delays.
	Sleep      func(context.Context, time.Duration) error
	HTTPClient *http.Client
	// HealthBaseURL overrides the probe target (useful for tests and for
	// deployments where the instance address is not the probe address).
	HealthBaseURL string
	Logger        *slog.Logger
	// Users resolves the task owner's username to a user id so issued plugin
	// tokens bind to a real principal (API-driven installs run without a
	// session user context). When nil or the owner is unknown, tokens bind to
	// the bootstrap principal.
	Users UserLookup
}

// UserLookup resolves one local account by username (satisfied by
// *auth.Authenticator).
type UserLookup interface {
	GetUserByUsername(ctx context.Context, username string) (auth.User, error)
}

// Installer executes plugin install tasks.
type Installer struct {
	cfg Config
}

// New builds an installer. A store is mandatory; the other dependencies are
// checked when the step that needs them runs, so a connect-only install can
// work without an image resolver.
func New(cfg Config) *Installer {
	if cfg.Store == nil {
		panic("plugininstall: store is required")
	}
	if cfg.Sleep == nil {
		cfg.Sleep = func(ctx context.Context, d time.Duration) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(d):
				return nil
			}
		}
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 5 * time.Second}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}

	return &Installer{cfg: cfg}
}

// Enqueue records a new install task. Only one queued/running task may own a
// plugin id, so a double click cannot provision two instances.
func (i *Installer) Enqueue(ctx context.Context, req Request, owner string) (*store.HostTask, error) {
	if err := validateRequest(req, i.cfg.SigningKey); err != nil {
		return nil, err
	}
	plan, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("plugininstall: encode plan: %w", err)
	}
	tasks, err := i.cfg.Store.ListHostTasks(ctx, "", "", 0)
	if err != nil {
		return nil, fmt.Errorf("plugininstall: list install tasks: %w", err)
	}
	for _, task := range tasks {
		if task.Type != TaskType {
			continue
		}
		var existing Request
		if json.Unmarshal([]byte(task.Plan), &existing) == nil && existing.PluginID == req.PluginID &&
			(task.State == store.HostTaskQueued || task.State == store.HostTaskRunning || task.State == store.HostTaskDispatched) {
			return nil, fmt.Errorf("%w: install for %s is already running", store.ErrConflict, req.PluginID)
		}
	}

	now := time.Now().UTC()
	task := &store.HostTask{
		ID:             store.NewID(),
		Type:           TaskType,
		State:          store.HostTaskQueued,
		Cluster:        req.Cluster,
		Member:         req.Member,
		Plan:           string(plan),
		PlanHash:       planHash(plan),
		IdempotencyKey: "plugin-install:" + req.PluginID,
		CreatedBy:      owner,
		CreatedAt:      now,
		UpdatedAt:      now,
		Attempt:        1,
	}
	if err := i.cfg.Store.CreateHostTask(ctx, task); err != nil {
		return nil, fmt.Errorf("plugininstall: create task: %w", err)
	}
	_ = i.cfg.Store.AppendHostTaskEvent(ctx, &store.HostTaskEvent{
		ID: store.NewID(), TaskID: task.ID, At: now,
		State: store.HostTaskQueued, Message: "queued: " + req.PluginID,
	})

	return task, nil
}

func validateRequest(req Request, signingKey []byte) error {
	if strings.TrimSpace(req.PluginID) == "" {
		return fmt.Errorf("%w: plugin id is required", ErrInvalidRequest)
	}
	if req.Manifest.ID != req.PluginID {
		return fmt.Errorf("%w: manifest id %q does not match %q", ErrInvalidRequest, req.Manifest.ID, req.PluginID)
	}
	if err := req.Manifest.Validate(); err != nil {
		return err
	}
	// The format/mount step runs against the instance name before instance
	// creation. An empty name would silently format a phantom instance, so
	// require an explicit name whenever a data disk is requested.
	if req.DataDiskGB > 0 || (req.Manifest.Install.DataDisk.Required && req.Manifest.Install.DataDisk.DefaultGB > 0) {
		if strings.TrimSpace(req.Instance) == "" {
			return fmt.Errorf("%w: instance is required when a data disk is requested", ErrInvalidRequest)
		}
	}
	if req.Manifest.Tier == plugin.TierCommunity && len(req.Approvals) > 0 {
		return fmt.Errorf("%w: community plugins cannot declare wiring", ErrInvalidRequest)
	}
	if req.ConnectOnly {
		target, err := url.Parse(strings.TrimSpace(req.Upstream))
		if err != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Host == "" {
			return fmt.Errorf("%w: connect-only installs require an absolute http(s) upstream", ErrInvalidRequest)
		}
		req.Upstream = strings.TrimRight(strings.TrimSpace(req.Upstream), "/")
	}
	if req.LANAccess {
		if req.ConnectOnly {
			return fmt.Errorf("%w: LAN access requires a deployed instance", ErrInvalidRequest)
		}
		if net.ParseIP(strings.TrimSpace(req.LANListenIP)) == nil {
			return fmt.Errorf("%w: LAN access needs a valid listen IP", ErrInvalidRequest)
		}
		if req.LANPort < 0 || req.LANPort > 65535 {
			return fmt.Errorf("%w: LAN port must be between 1 and 65535", ErrInvalidRequest)
		}
	}
	if req.ManifestSignature != "" && !plugin.VerifySignature([]byte(req.ManifestRaw()), req.ManifestSignature, signingKey) {
		return fmt.Errorf("%w: manifest signature is invalid", ErrInvalidRequest)
	}

	return nil
}

// ManifestRaw is populated by the manifest loader when a signature has to be
// checked. The plan itself stores only the parsed manifest and its signature;
// the loader recomputes the signed bytes before enqueuing.
func (r Request) ManifestRaw() []byte {
	if len(r.SignedManifestBytes) > 0 {
		return r.SignedManifestBytes
	}
	return nil
}

// Handler adapts the installer to taskrunner's lease/event model. A fleet
// instance with HA enabled claims plugin installs just like host tasks.
func (i *Installer) Handler() taskrunner.Handler {
	return func(ctx context.Context, task *store.HostTask) (string, error) {
		if task.Type != TaskType {
			return "", fmt.Errorf("plugininstall: unexpected task type %q", task.Type)
		}
		if err := i.execute(ctx, task); err != nil {
			return "", err
		}

		return "installed", nil
	}
}

// RunTask executes a queued or failed task in the calling process. It is used
// by single-instance deployments and by the synchronous compatibility endpoint.
func (i *Installer) RunTask(ctx context.Context, id string) error {
	task, err := i.cfg.Store.GetHostTask(ctx, id)
	if err != nil {
		return err
	}
	if task.Type != TaskType {
		return fmt.Errorf("%w: task %s is not a plugin install", ErrInvalidRequest, id)
	}
	if task.State == store.HostTaskCanceled {
		return ErrCanceled
	}
	if terminal(task.State) {
		return fmt.Errorf("%w: task is %s", store.ErrConflict, task.State)
	}
	now := time.Now().UTC()
	task.State = store.HostTaskRunning
	task.StartedAt = now
	task.UpdatedAt = now
	if err := i.cfg.Store.UpdateHostTask(ctx, task); err != nil {
		return fmt.Errorf("plugininstall: start task: %w", err)
	}
	_ = i.cfg.Store.AppendHostTaskEvent(ctx, &store.HostTaskEvent{
		ID: store.NewID(), TaskID: task.ID, At: now,
		State: store.HostTaskRunning, Message: "started",
	})

	err = i.execute(ctx, task)
	i.finish(ctx, task, err)

	return err
}

func (i *Installer) finish(ctx context.Context, task *store.HostTask, runErr error) {
	now := time.Now().UTC()
	task.UpdatedAt = now
	task.FinishedAt = now
	if runErr != nil {
		task.State = store.HostTaskFailed
		task.Result = "failed"
		task.Error = runErr.Error()
		task.ErrorCode = "install_failed"
	} else {
		task.State = store.HostTaskSucceeded
		task.Result = "succeeded"
		task.Error = ""
		task.ErrorCode = ""
	}
	if err := i.cfg.Store.UpdateHostTask(context.Background(), task); err != nil {
		i.cfg.Logger.Error("update plugin install task", "task", task.ID, "error", err)
	}
	state := task.State
	message := task.Result
	if errors.Is(runErr, ErrCanceled) {
		state = store.HostTaskCanceled
		message = "canceled"
	}
	_ = i.cfg.Store.AppendHostTaskEvent(context.Background(), &store.HostTaskEvent{
		ID: store.NewID(), TaskID: task.ID, At: now, State: state, Message: message,
	})
	if i.cfg.Registry != nil {
		i.cfg.Registry.Publish(ctx, plugin.Event{
			Type: plugin.EventHostTaskCompleted, Subject: task.ID,
			Payload: map[string]string{"plugin": task.IdempotencyKey, "result": message},
		})
	}
}

// Cancel requests cooperative cancellation; the next checkpoint observes it.
func (i *Installer) Cancel(ctx context.Context, id string) error {
	task, err := i.cfg.Store.GetHostTask(ctx, id)
	if err != nil {
		return err
	}
	if terminal(task.State) {
		return fmt.Errorf("%w: task is %s", store.ErrConflict, task.State)
	}
	task.State = store.HostTaskCanceled
	task.UpdatedAt = time.Now().UTC()
	if err := i.cfg.Store.UpdateHostTask(ctx, task); err != nil {
		return fmt.Errorf("plugininstall: cancel task: %w", err)
	}
	_ = i.cfg.Store.AppendHostTaskEvent(ctx, &store.HostTaskEvent{
		ID: store.NewID(), TaskID: task.ID, At: task.UpdatedAt,
		State: store.HostTaskCanceled, Message: "cancel requested",
	})

	return nil
}

// Resume re-queues a failed task from its last successful checkpoint.
func (i *Installer) Resume(ctx context.Context, id string) error {
	task, err := i.cfg.Store.GetHostTask(ctx, id)
	if err != nil {
		return err
	}
	if task.State != store.HostTaskFailed && task.State != store.HostTaskCanceled {
		return fmt.Errorf("%w: only failed or canceled tasks can resume", store.ErrConflict)
	}
	task.State = store.HostTaskQueued
	task.Attempt++
	task.Error = ""
	task.ErrorCode = ""
	task.UpdatedAt = time.Now().UTC()
	if err := i.cfg.Store.UpdateHostTask(ctx, task); err != nil {
		return fmt.Errorf("plugininstall: resume task: %w", err)
	}
	_ = i.cfg.Store.AppendHostTaskEvent(ctx, &store.HostTaskEvent{
		ID: store.NewID(), TaskID: task.ID, At: task.UpdatedAt,
		State: store.HostTaskQueued, Message: fmt.Sprintf("resume attempt %d", task.Attempt),
	})

	return nil
}

func terminal(state string) bool {
	switch state {
	case store.HostTaskSucceeded, store.HostTaskFailed, store.HostTaskCanceled:
		return true
	default:
		return false
	}
}

func (i *Installer) execute(ctx context.Context, task *store.HostTask) error {
	var req Request
	if err := json.Unmarshal([]byte(task.Plan), &req); err != nil {
		return fmt.Errorf("plugininstall: decode plan: %w", err)
	}
	cp := decodeCheckpoint(task.Progress)

	for step := cp.Step; step < len(stepNames); step++ {
		current, err := i.cfg.Store.GetHostTask(ctx, task.ID)
		if err != nil {
			return fmt.Errorf("plugininstall: read task state: %w", err)
		}
		if current.State == store.HostTaskCanceled {
			i.rollback(ctx, task, cp.Step)
			return ErrCanceled
		}
		if err := i.runStep(ctx, &req, &cp, step, task.CreatedBy); err != nil {
			i.rollback(ctx, task, cp.Step)
			return fmt.Errorf("plugininstall: step %s: %w", stepNames[step], err)
		}
		cp.Step = step + 1
		if err := i.saveProgress(ctx, task, cp, step); err != nil {
			return err
		}
	}

	return nil
}

func (i *Installer) saveProgress(ctx context.Context, task *store.HostTask, cp checkpoint, step int) error {
	raw, err := json.Marshal(cp)
	if err != nil {
		return fmt.Errorf("plugininstall: encode checkpoint: %w", err)
	}
	task.Progress = string(raw)
	task.UpdatedAt = time.Now().UTC()
	if err := i.cfg.Store.UpdateHostTask(ctx, task); err != nil {
		return fmt.Errorf("plugininstall: save checkpoint: %w", err)
	}
	_ = i.cfg.Store.AppendHostTaskEvent(ctx, &store.HostTaskEvent{
		ID: store.NewID(), TaskID: task.ID, At: task.UpdatedAt,
		State: task.State, Message: "checkpoint: " + stepNames[step],
	})

	return nil
}

func decodeCheckpoint(raw string) checkpoint {
	var cp checkpoint
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &cp)
	}
	if cp.Step < 0 || cp.Step > len(stepNames) {
		cp.Step = 0
	}

	return cp
}

func (i *Installer) runStep(ctx context.Context, req *Request, cp *checkpoint, step int, owner string) error {
	switch step {
	case 0: // validate
		return req.Manifest.Validate()
	case 1: // placement
		if req.ConnectOnly {
			return nil
		}
		if req.Cluster != "" {
			cp.Cluster = req.Cluster
		} else if i.cfg.Clusters != nil {
			for _, summary := range i.cfg.Clusters.List() {
				if summary.Online {
					cp.Cluster = summary.Name
					break
				}
			}
		}
		if cp.Cluster == "" {
			return fmt.Errorf("%w: no online cluster found", ErrInvalidRequest)
		}
		cp.Member = req.Member
		if cp.Member == "" && i.cfg.Clusters != nil {
			for _, summary := range i.cfg.Clusters.List() {
				if summary.Name != cp.Cluster {
					continue
				}
				for _, member := range summary.Members {
					if member.Status == "Online" {
						cp.Member = member.Name
						break
					}
				}
			}
		}
	case 2: // image
		if req.ConnectOnly {
			return nil
		}
		if i.cfg.Images == nil {
			return errors.New("image resolver is not configured")
		}
		fingerprint, err := i.cfg.Images.Resolve(ctx, cp.Cluster, req.Image)
		if err != nil {
			importer, ok := i.cfg.Images.(ImageImporter)
			if !ok {
				return err
			}
			fingerprint, err = importer.Import(ctx, cp.Cluster, req.Image)
			if err != nil {
				return fmt.Errorf("import image %q: %w", req.Image, err)
			}
		}
		cp.Image = fingerprint
	case 3: // data disk
		size := req.DataDiskGB
		if size == 0 && req.Manifest.Install.DataDisk.Required {
			size = req.Manifest.Install.DataDisk.DefaultGB
		}
		if size <= 0 || i.cfg.Instances == nil {
			return nil
		}
		pool := firstNonEmpty(req.StoragePool, "default")
		volume := "plugin-" + req.PluginID + "-data"
		req.Filesystem = firstNonEmpty(req.Filesystem, req.Manifest.Install.DataDisk.Filesystem)
		req.MountPoint = firstNonEmpty(req.MountPoint, req.Manifest.Install.DataDisk.MountPoint)
		if err := i.cfg.Instances.CreateVolume(cp.Cluster, pool, instances.VolumeRequest{
			Name: volume, Size: fmt.Sprintf("%dGiB", size),
			Config: map[string]string{"size": fmt.Sprintf("%dGiB", size)},
		}); err != nil {
			return fmt.Errorf("allocate data volume: %w", err)
		}
		cp.Volume = volume
		cp.StoragePool = pool
		// The format step runs before instance creation, so the name must be
		// known here rather than only at step 5.
		cp.Instance = firstNonEmpty(req.Instance, "fleet-"+req.PluginID)
	case 4: // format and mount
		if cp.Volume == "" {
			return nil
		}
		if strings.TrimSpace(cp.Instance) == "" {
			return fmt.Errorf("%w: instance is required to format a data disk", ErrInvalidRequest)
		}
		result, err := i.cfg.Instances.RunOps(ctx, cp.Cluster, cp.Instance, instances.OpsRequest{
			Action: "run-script", Script: plugin.DataDiskScript(req.Manifest, req.DataDiskGB),
		})
		if err != nil {
			return err
		}
		if result.ExitCode != 0 {
			return fmt.Errorf("format script exited %d: %s", result.ExitCode, result.Stderr)
		}
	case 5: // create instance
		if req.ConnectOnly {
			return nil
		}
		if i.cfg.Instances == nil {
			return errors.New("instance service is not configured")
		}
		cp.Instance = firstNonEmpty(req.Instance, "fleet-"+req.PluginID)
		create := instances.CreateRequest{
			Name: cp.Instance, Type: "container", Image: cp.Image,
			CPU: firstNonEmpty(req.CPU, "2"), Memory: firstNonEmpty(req.Memory, "2GiB"),
			RootDiskSize: firstNonEmpty(req.Disk, "20GiB"), StoragePool: firstNonEmpty(req.StoragePool, "default"),
			Network: firstNonEmpty(req.Network, req.Manifest.Install.Defaults.Network, "incusbr0"),
			Member:  cp.Member, Start: boolPtr(true),
		}
		if cp.Volume != "" {
			create.Disks = []instances.DiskSpec{{
				Name: "data", Path: firstNonEmpty(req.MountPoint, "/data"),
				Pool: cp.StoragePool, Source: cp.Volume,
			}}
		}
		if _, err := i.cfg.Instances.Create(ctx, cp.Cluster, create); err != nil {
			return err
		}
	case 6: // inject rendered configuration
		if req.ConnectOnly {
			return nil
		}
		values, err := plugin.RenderTemplates(req.Manifest, req.TemplateValues)
		if err != nil {
			return err
		}
		content := []byte(plugin.ConfigEnv(values))
		// The instance was started moments ago, so its file relay is not
		// always serving yet: retry the upload. Writing the env file through
		// the file API instead of running a script also works on OCI service
		// images that ship no shell (VictoriaLogs).
		_ = i.cfg.Instances.MkdirDir(cp.Cluster, cp.Instance, "/etc/fleet-plugin")
		const injectAttempts = 5
		injectSleep := 3 * time.Second
		var lastErr error
		for attempt := 0; attempt < injectAttempts; attempt++ {
			if attempt > 0 && i.cfg.Sleep != nil {
				if err := i.cfg.Sleep(ctx, injectSleep); err != nil {
					return err
				}
			}
			lastErr = i.cfg.Instances.UploadFile(cp.Cluster, cp.Instance, "/etc/fleet-plugin/config.env", content)
			if lastErr == nil {
				break
			}
		}
		if lastErr != nil {
			return lastErr
		}
	case 7: // health check gates wiring activation
		// Attach the LAN proxy before probing: the task may run on a fleet node
		// that cannot route the instance's bridge subnet, while the LAN address
		// is reachable from every node and is what external clients use.
		healthBase := ""
		if req.LANAccess {
			if err := i.ensureLANProxy(ctx, req, cp); err != nil {
				return err
			}
			port := req.LANPort
			if port == 0 {
				port = pluginUpstreamPort(req.Manifest)
			}
			healthBase = fmt.Sprintf("http://%s:%d", strings.TrimSpace(req.LANListenIP), port)
		}
		upstream, err := i.waitHealthyAt(ctx, req, cp, healthBase)
		if req.LANAccess && err == nil {
			// Publish the address that is reachable from every fleet node, not
			// just from the member's bridge.
			upstream = healthBase
		}
		if err != nil {
			if i.cfg.Store != nil {
				_ = i.cfg.Store.RecordPluginHealth(ctx, &store.PluginHealthSample{
					PluginID: req.PluginID, Status: "failed", Detail: err.Error(),
				})
			}
			return err
		}
		if i.cfg.Store != nil && !req.ConnectOnly {
			_ = i.cfg.Store.RecordPluginHealth(ctx, &store.PluginHealthSample{
				PluginID: req.PluginID, Status: "healthy", Detail: "health probe succeeded",
			})
		}
		cp.Upstream = upstream
	case 8: // activate approved wiring
		if i.cfg.Registry == nil {
			return errors.New("plugin registry is not configured")
		}
		if _, exists := i.cfg.Registry.Get(req.PluginID); !exists {
			if err := i.cfg.Registry.Register(plugin.Descriptor(req.Manifest)); err != nil {
				return fmt.Errorf("register installed plugin: %w", err)
			}
		}
		for _, key := range req.Approvals {
			if !req.Manifest.Capabilities.DeclaresWiring(key) {
				return fmt.Errorf("%w: wiring key %q was not declared by %s", ErrInvalidRequest, key, req.PluginID)
			}
			if err := i.cfg.Store.UpsertPluginWiring(ctx, &store.PluginWiring{
				PluginID: req.PluginID, Key: key, Value: cp.Upstream,
				DefaultValue: req.Defaults[key], Enabled: true, Approved: true,
			}); err != nil {
				return fmt.Errorf("persist wiring: %w", err)
			}
			if err := i.cfg.Registry.SetWiring(req.PluginID, key, cp.Upstream); err != nil {
				return err
			}
			cp.WiringActivated = append(cp.WiringActivated, key)
		}
	case 9: // publish the manager entry, scoped token, and event webhook
		entry := &store.InstalledPlugin{
			ID: req.PluginID, Name: firstNonEmpty(req.Name, req.Manifest.Name),
			Version: req.Manifest.Version, Upstream: cp.Upstream,
			UIPath: "/plugin/" + req.PluginID, Role: "viewer",
			Cluster: cp.Cluster, Instance: cp.Instance, ExternalURL: req.externalURL(),
			Enabled: true,
		}
		if i.cfg.Auth != nil {
			// Bind the token to the task owner's user; API-driven installs run
			// without a session user context and fall back to the bootstrap
			// principal (CreateAPIToken refuses empty user ids).
			userID := ""
			if i.cfg.Users != nil && strings.TrimSpace(owner) != "" {
				u, err := i.cfg.Users.GetUserByUsername(ctx, owner)
				if err != nil && !errors.Is(err, auth.ErrUserNotFound) {
					return fmt.Errorf("resolve install owner %q: %w", owner, err)
				}
				if err == nil {
					userID = u.ID
				}
			}
			if userID == "" {
				userID = auth.BootstrapUserID
			}
			token, _, err := i.cfg.Auth.CreateAPIToken(ctx, auth.CreateTokenRequest{
				Name: "plugin-" + req.PluginID, Scopes: []auth.Scope{auth.ScopeReadPlugins},
				PluginID: req.PluginID, InstanceID: cp.Instance,
				UserID: userID, Username: owner,
			})
			if err != nil {
				return fmt.Errorf("issue plugin token: %w", err)
			}
			entry.TokenID = token.ID
		}
		if err := i.cfg.Store.CreateInstalledPlugin(ctx, entry); err != nil {
			return fmt.Errorf("publish installed plugin: %w", err)
		}
		if len(req.Manifest.Capabilities.EventWebhook.Events) > 0 && i.cfg.Registry != nil &&
			!plugin.SinkOwnsWebhook(i.cfg.Registry, req.Manifest) {
			sub, err := plugin.NewWebhookSubscriber(plugin.WebhookConfig{
				ID: req.PluginID, BaseURL: cp.Upstream, Path: req.Manifest.Capabilities.EventWebhook.Path,
				Events: req.Manifest.Capabilities.EventWebhook.Events,
				Secret: string(i.webhookSecret()),
			})
			if err != nil {
				return err
			}
			if err := i.cfg.Registry.RegisterSubscriber(req.PluginID, sub); err != nil {
				return err
			}
		}
		if i.cfg.Store != nil {
			_ = i.cfg.Store.RecordPluginEvent(ctx, &store.PluginEvent{
				PluginID: req.PluginID, Kind: "delivery", Message: "plugin installed and published",
			})
		}
	}

	return nil
}

func (i *Installer) rollback(_ context.Context, task *store.HostTask, completed int) {
	var req Request
	_ = json.Unmarshal([]byte(task.Plan), &req)
	var cp checkpoint
	_ = json.Unmarshal([]byte(task.Progress), &cp)

	// Reverse steps 9→3. Steps without external effects are skipped; each
	// executed rollback is recorded so an operator sees what was undone.
	for step := completed - 1; step >= 2; step-- {
		var err error
		switch step {
		case 9:
			err = i.cfg.Store.DeleteInstalledPlugin(context.Background(), req.PluginID)
		case 8:
			if i.cfg.Registry != nil {
				err = i.cfg.Registry.ClearWiring(req.PluginID)
			}
		case 5:
			if cp.Instance != "" && i.cfg.Instances != nil {
				err = i.cfg.Instances.Delete(context.Background(), cp.Cluster, cp.Instance, true, true)
			}
		case 3:
			if cp.Volume != "" && i.cfg.Instances != nil {
				err = i.cfg.Instances.DeleteVolume(cp.Cluster, cp.StoragePool, cp.Volume)
			}
		default:
			continue
		}
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			i.cfg.Logger.Warn("plugin install rollback failed", "task", task.ID, "step", stepNames[step], "error", err)
		}
		_ = i.cfg.Store.AppendHostTaskEvent(context.Background(), &store.HostTaskEvent{
			ID: store.NewID(), TaskID: task.ID, At: time.Now().UTC(),
			State: task.State, Message: "rollback: " + stepNames[step],
		})
	}
	// A resumed task must replay the undone steps (at least the data disk),
	// otherwise it would attach a volume that no longer exists.
	if completed > 3 {
		cp.Step = 2
		if raw, err := json.Marshal(cp); err == nil {
			task.Progress = string(raw)
			_ = i.cfg.Store.UpdateHostTask(context.Background(), task)
		}
	}
}

func (i *Installer) waitHealthy(ctx context.Context, req *Request, cp *checkpoint) (string, error) {
	return i.waitHealthyAt(ctx, req, cp, "")
}

// waitHealthyAt probes the health endpoint, optionally through an explicit
// base URL (the LAN address) instead of the instance bridge address.
func (i *Installer) waitHealthyAt(ctx context.Context, req *Request, cp *checkpoint, overrideBase string) (string, error) {
	// A connect-only plugin points at a service fleet did not create. The
	// operator supplied the URL, so do not gate the install on a probe of a
	// service that may not be running yet.
	if req.ConnectOnly {
		return strings.TrimRight(req.Upstream, "/"), nil
	}
	upstream := req.Upstream
	if upstream == "" && i.cfg.Instances != nil {
		detail, err := i.cfg.Instances.Get(cp.Cluster, cp.Instance)
		if err != nil {
			return "", fmt.Errorf("read instance address: %w", err)
		}
		ip := ""
		for _, address := range detail.IPv4 {
			if strings.TrimSpace(address) != "" {
				ip = strings.TrimSpace(address)
				break
			}
		}
		if ip == "" {
			return "", fmt.Errorf("%w: instance %s has no address", ErrInvalidRequest, cp.Instance)
		}
		port := healthPort(req)
		upstream = fmt.Sprintf("http://%s:%d", ip, port)
	}
	upstream = strings.TrimRight(upstream, "/")
	endpoint := firstNonEmpty(req.Manifest.Health.Endpoint, "/health")

	base := i.cfg.HealthBaseURL
	if base == "" {
		base = overrideBase
	}
	if base == "" {
		base = upstream
	}
	url := strings.TrimRight(base, "/") + endpoint
	delay := time.Duration(req.HealthDelayMS) * time.Millisecond
	if delay <= 0 {
		delay = time.Duration(req.Manifest.Health.InitialDelaySeconds) * time.Second
	}
	interval := time.Duration(req.HealthIntervalMS) * time.Millisecond
	if interval <= 0 {
		interval = time.Duration(req.Manifest.Health.IntervalSeconds) * time.Second
	}
	threshold := req.HealthFailureThreshold
	if threshold <= 0 {
		threshold = req.Manifest.Health.FailureThreshold
	}
	if threshold <= 0 {
		threshold = 5
	}
	if err := i.cfg.Sleep(ctx, delay); err != nil {
		return "", err
	}
	lastDetail := "no response"
	for attempt := 1; attempt <= threshold; attempt++ {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return "", fmt.Errorf("plugininstall: health request: %w", err)
		}
		resp, err := i.cfg.HTTPClient.Do(request)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return upstream, nil
			}
			lastDetail = fmt.Sprintf("status %d", resp.StatusCode)
		} else {
			lastDetail = err.Error()
		}
		if attempt < threshold {
			if err := i.cfg.Sleep(ctx, interval); err != nil {
				return "", err
			}
		}
	}

	return "", fmt.Errorf("%w: plugin %s did not become healthy after %d probes (last: %s)", ErrInvalidRequest, req.PluginID, threshold, lastDetail)
}

func healthPort(req *Request) int {
	for _, candidate := range []string{
		req.TemplateValues["listen_port"],
		func() string {
			for _, t := range req.Manifest.Install.Templates {
				if t.Type == plugin.TemplatePort && t.Default != "" {
					return t.Default
				}
			}
			return ""
		}(),
	} {
		if port, err := strconv.Atoi(candidate); err == nil && port > 0 && port <= 65535 {
			return port
		}
	}
	if req.Manifest.Capabilities.ProxyUI.UpstreamPort > 0 {
		return req.Manifest.Capabilities.ProxyUI.UpstreamPort
	}

	return 8080
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}

	return ""
}

// webhookSecret returns the configured independent webhook secret. When none
// was configured it generates a random per-process secret rather than deriving
// one from the manifest signing key, and warns so operators can fix the config.
func (i *Installer) webhookSecret() []byte {
	if len(i.cfg.WebhookSecret) > 0 {
		return i.cfg.WebhookSecret
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		// crypto/rand failing means the runtime has no entropy; a derived value
		// is better than an empty signature but is explicitly not a secret.
		i.cfg.Logger.Warn("plugin webhook secret unavailable, falling back to derived value", "error", err)
		return []byte("insecure-ephemeral-webhook-secret")
	}
	i.cfg.Logger.Warn("plugin webhook secret is not configured; using an ephemeral random secret (set plugins.events.secret_file)")
	i.cfg.WebhookSecret = secret

	return secret
}

func boolPtr(value bool) *bool { return &value }

func planHash(plan []byte) string {
	sum := sha256.Sum256(plan)
	return fmt.Sprintf("%x", sum[:])
}

// pluginUpstreamPort is the port the service listens on inside its instance.
func pluginUpstreamPort(m plugin.Manifest) int {
	if m.Capabilities.ProxyUI.UpstreamPort > 0 {
		return m.Capabilities.ProxyUI.UpstreamPort
	}

	return m.Capabilities.ProxyAPI.UpstreamPort
}

// externalURL is the LAN address recorded with a published plugin. Empty when
// the operator did not ask for LAN access.
func (r Request) externalURL() string {
	if !r.LANAccess {
		return ""
	}
	port := r.LANPort
	if port == 0 {
		port = pluginUpstreamPort(r.Manifest)
	}
	if strings.TrimSpace(r.LANListenIP) == "" || port == 0 {
		return ""
	}

	return fmt.Sprintf("http://%s:%d", strings.TrimSpace(r.LANListenIP), port)
}

// ensureLANProxy attaches a host-side proxy device so LAN clients reach the
// service directly. The connect target is resolved inside the instance's
// network namespace, hence loopback. It is idempotent: a resumed task reuses an
// already-correct device instead of failing on a duplicate name.
func (i *Installer) ensureLANProxy(ctx context.Context, req *Request, cp *checkpoint) error {
	if i.cfg.Instances == nil {
		return errors.New("instance service is not configured")
	}
	ip := strings.TrimSpace(req.LANListenIP)
	if ip == "" {
		return fmt.Errorf("%w: LAN listen address is required", ErrInvalidRequest)
	}
	port := req.LANPort
	if port == 0 {
		port = pluginUpstreamPort(req.Manifest)
	}
	if port < 1 || port > 65535 {
		return fmt.Errorf("%w: LAN port %d is invalid", ErrInvalidRequest, port)
	}
	target := pluginUpstreamPort(req.Manifest)
	if target < 1 {
		return fmt.Errorf("%w: plugin manifest declares no upstream port", ErrInvalidRequest)
	}
	listen := fmt.Sprintf("tcp:%s:%d", ip, port)
	connect := fmt.Sprintf("tcp:127.0.0.1:%d", target)
	if detail, err := i.cfg.Instances.Get(cp.Cluster, cp.Instance); err == nil {
		if device, ok := detail.Devices["lan-access"]; ok &&
			device["listen"] == listen && device["connect"] == connect {
			return nil
		}
	}
	if _, err := i.cfg.Instances.AttachDevice(ctx, cp.Cluster, cp.Instance, instances.DeviceRequest{
		Name: "lan-access", Type: "proxy", Listen: listen, Connect: connect,
	}); err != nil {
		return fmt.Errorf("attach LAN proxy %s: %w", listen, err)
	}

	return nil
}
