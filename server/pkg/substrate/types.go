package substrate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	ateapipb "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"

	"guild.dev/server/pkg/harnesspb"
	"guild.dev/server/pkg/sandboxpb"
)

const (
	// Default Substrate service endpoints in namespace ate-system.
	DefaultAPITarget        = "dns:///api.ate-system.svc:443"
	DefaultAPIServerName    = "api.ate-system.svc"
	DefaultRouterAddr       = "atenet-router.ate-system.svc:443"
	DefaultRouterServerName = "atenet-router.ate-system.svc"
	DefaultIDPIssuer        = "https://idp.ate-system.svc"
	DefaultIDPJWKSURL       = "https://idp.ate-system.svc/openid/v1/jwks"

	// Default Kubernetes projected volume paths for SPIFFE mTLS and CA trust.
	DefaultCAFile               = "/var/run/secrets/ate/ca/ca.crt"
	DefaultCredentialBundleFile = "/var/run/secrets/ate/identity/credential-bundle.pem"

	// Default Guild resource names and container paths.
	DefaultAtespace                  = "guild"
	DefaultEgressPolicyName          = "default"
	DefaultContainerName             = "harness"
	DefaultActorNamePrefix           = "thread"
	DefaultDataMountPath             = "/data"
	DefaultSystemInfoMountPath       = "/run/ate/system-info"
	DefaultWakeupProbePath           = "/readyz"
	DefaultWakeupProbePort           = int32(8081)
	DefaultWakeupProbeTimeoutSeconds = int32(30)
	DefaultCPUMillicores             = int64(2000)
	DefaultMemoryBytes               = int64(2 * 1024 * 1024 * 1024) // 2 GiB

	// Substrate hard limits on ActorTemplate env vars and image references.
	MaxEnvVars     = 32
	MaxEnvNameLen  = 256
	MaxEnvValueLen = 32768
	MaxImageRefLen = 512
	MaxDNSLabelLen = 63

	// Substrate gRPC metadata headers.
	PreviewAllowedHeader = "ate-preview-allowed"
	TargetActorHeader    = "ate-target-actor"

	// ActorJWT audiences and expiration defaults.
	AudienceGuildGateway             = "guild-gateway"
	AudienceGuildControl             = "guild-control"
	DefaultActorJWTExpirationSeconds = int64(300)

	// Substrate built-in trust bundle names for SystemInfoVolumeSource.
	TrustBundleEgressMITM  = "egress-mitm.ate.dev"
	TrustBundleSystemRoots = "system-roots.ate.dev"
)

// SnapshotFidelity selects the snapshot layer captured by Substrate on suspend.
type SnapshotFidelity string

const (
	// SnapshotFidelityVolumes snapshots only durable volumes (/data). Default for v0.9.
	SnapshotFidelityVolumes SnapshotFidelity = "VOLUMES"
	// SnapshotFidelityRootfs snapshots durable volumes plus rootfs changes.
	SnapshotFidelityRootfs SnapshotFidelity = "ROOTFS"
	// SnapshotFidelityMemory snapshots durable volumes, rootfs, and process memory.
	SnapshotFidelityMemory SnapshotFidelity = "MEMORY"
)

// ToProto converts SnapshotFidelity into the Substrate protobuf enum.
// Empty defaults to SNAPSHOT_FIDELITY_VOLUMES per Guild v0.9 contract.
func (f SnapshotFidelity) ToProto() (ateapipb.SnapshotFidelity, error) {
	switch strings.ToUpper(strings.TrimSpace(string(f))) {
	case "", string(SnapshotFidelityVolumes):
		return ateapipb.SnapshotFidelity_SNAPSHOT_FIDELITY_VOLUMES, nil
	case string(SnapshotFidelityRootfs):
		return ateapipb.SnapshotFidelity_SNAPSHOT_FIDELITY_ROOTFS, nil
	case string(SnapshotFidelityMemory):
		return ateapipb.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY, nil
	default:
		return ateapipb.SnapshotFidelity_SNAPSHOT_FIDELITY_UNSPECIFIED, fmt.Errorf("unsupported snapshot fidelity %q", f)
	}
}

// Manager is the control-plane and harness-dialing boundary over Agent Substrate.
// Real deployments use *Client; tests swap in *subtest.MockManager seamlessly.
type Manager interface {
	EnsureAtespace(ctx context.Context, name string) error
	EnsureActorTemplate(ctx context.Context, spec TemplateSpec) (templateName string, err error)
	ProvisionActor(ctx context.Context, spec ActorSpec) (*ActorHandle, error)
	GetActor(ctx context.Context, atespace, name string) (*ActorInfo, error)
	ResumeActor(ctx context.Context, atespace, name string) (*ActorInfo, error)
	SuspendActor(ctx context.Context, atespace, name string, sync bool) error
	RevertActor(ctx context.Context, atespace, name string) error
	DeleteActor(ctx context.Context, atespace, name string) error
	DialHarness(ctx context.Context, atespace, actorName string) (harnesspb.HarnessServiceClient, context.Context, error)
	DialSandbox(ctx context.Context, atespace, actorName string) (sandboxpb.SandboxServiceClient, error)
	Close() error
}

// TemplateSpec describes an immutable, content-addressed Substrate ActorTemplate.
type TemplateSpec struct {
	Atespace                  string
	HarnessName               string
	ContainerName             string
	Image                     string
	Command                   []string
	Args                      []string
	Env                       map[string]string
	CPUMillicores             int64
	MemoryBytes               int64
	WorkerSelector            map[string]string
	WakeupProbePath           string
	WakeupProbePort           int32
	WakeupProbeTimeoutSeconds int32
	PreferredFidelity         SnapshotFidelity
	SnapshotStorageLocation   string
	DisableGoldenSnapshot     bool
	GoldenEgressPolicy        *ateapipb.EgressPolicyTemplate
	IncludeMITMTrustBundle    bool
	DataMountPath             string
	SystemInfoMountPath       string
	AllowPreview              bool
}

// ActorSpec describes a new Substrate Actor to provision using the mandatory
// 4-step sequence: CreateActor -> OnCreated -> CreateActorEgressPolicy -> ResumeActor.
type ActorSpec struct {
	Atespace       string
	NamePrefix     string // e.g. "thread" or "sub"; defaults to "thread"
	TemplateName   string
	WorkerSelector map[string]string
	EgressPolicy   *ateapipb.EgressPolicy
	// OnCreated runs synchronously after CreateActor (with the immutable Actor UID)
	// and BEFORE CreateActorEgressPolicy and ResumeActor. Callers persist
	// actor_bindings here. Any error triggers DeleteActor rollback.
	OnCreated func(ctx context.Context, handle *ActorHandle) error
}

// ActorHandle identifies a provisioned Actor returned by ProvisionActor.
type ActorHandle struct {
	Atespace     string
	Name         string
	UID          string
	TemplateName string
	State        ateapipb.ActorState
}

// ActorInfo describes the observed state of a Substrate Actor.
type ActorInfo struct {
	Atespace     string
	Name         string
	UID          string
	TemplateName string
	State        ateapipb.ActorState
	AssignedNode string
	CrashMessage string
	Raw          *ateapipb.Actor
}

var (
	dnsLabelRe       = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	sha256DigestRe   = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	nonDNSLabelChars = regexp.MustCompile(`[^a-z0-9-]+`)
)

// ValidateDNSLabel verifies that s is a valid RFC 1123 DNS label (k8s-short-name).
func ValidateDNSLabel(s string) error {
	if s == "" || len(s) > MaxDNSLabelLen || !dnsLabelRe.MatchString(s) {
		return fmt.Errorf("invalid DNS label %q", s)
	}
	return nil
}

// ValidateDigestPinnedImage verifies that an OCI image reference is pinned by
// an explicit @sha256:<64-hex> digest rather than a mutable tag.
func ValidateDigestPinnedImage(image string) error {
	if image == "" {
		return errors.New("container image is required")
	}
	if len(image) > MaxImageRefLen {
		return fmt.Errorf("container image exceeds max length %d", MaxImageRefLen)
	}
	if strings.ContainsAny(image, " \t\r\n") {
		return fmt.Errorf("container image %q contains whitespace", image)
	}
	at := strings.LastIndex(image, "@")
	if at <= 0 {
		return fmt.Errorf("container image %q must be digest-pinned with @sha256:...", image)
	}
	repo := image[:at]
	digest := image[at+1:]
	if repo == "" || strings.HasSuffix(repo, ":") || strings.HasSuffix(repo, "/") {
		return fmt.Errorf("container image %q has invalid repository before digest", image)
	}
	if !sha256DigestRe.MatchString(digest) {
		return fmt.Errorf("container image %q has invalid digest %q (expected sha256:<64 lowercase hex>)", image, digest)
	}
	return nil
}

// NeedsPreviewHeader reports whether Substrate requires outgoing gRPC metadata
// "ate-preview-allowed: true" for this template specification.
func (s TemplateSpec) NeedsPreviewHeader() bool {
	return s.AllowPreview || s.SnapshotStorageLocation != "" || s.GoldenEgressPolicy != nil
}

func (s TemplateSpec) normalizedDefaults() TemplateSpec {
	out := s
	if out.ContainerName == "" {
		out.ContainerName = DefaultContainerName
	}
	if out.WakeupProbePath == "" {
		out.WakeupProbePath = DefaultWakeupProbePath
	}
	if out.WakeupProbePort == 0 {
		out.WakeupProbePort = DefaultWakeupProbePort
	}
	if out.WakeupProbeTimeoutSeconds == 0 {
		out.WakeupProbeTimeoutSeconds = DefaultWakeupProbeTimeoutSeconds
	}
	if out.PreferredFidelity == "" {
		out.PreferredFidelity = SnapshotFidelityVolumes
	}
	if out.DataMountPath == "" {
		out.DataMountPath = DefaultDataMountPath
	}
	if out.SystemInfoMountPath == "" {
		out.SystemInfoMountPath = DefaultSystemInfoMountPath
	}
	return out
}

func (s TemplateSpec) effectiveEnv() map[string]string {
	norm := s.normalizedDefaults()
	env := make(map[string]string, len(norm.Env)+1)
	for k, v := range norm.Env {
		env[k] = v
	}
	if norm.IncludeMITMTrustBundle {
		if _, exists := env["SSL_CERT_FILE"]; !exists {
			env["SSL_CERT_FILE"] = strings.TrimRight(norm.SystemInfoMountPath, "/") + "/trust-bundle.pem"
		}
	}
	return env
}

// Validate checks all Substrate v1.0.0 ActorTemplate constraints before RPC dispatch.
func (s TemplateSpec) Validate() error {
	norm := s.normalizedDefaults()
	if err := ValidateDNSLabel(norm.Atespace); err != nil {
		return fmt.Errorf("atespace: %w", err)
	}
	if strings.TrimSpace(norm.HarnessName) == "" {
		return errors.New("harness_name is required")
	}
	if err := ValidateDNSLabel(norm.ContainerName); err != nil {
		return fmt.Errorf("container_name: %w", err)
	}
	if err := ValidateDigestPinnedImage(norm.Image); err != nil {
		return err
	}
	if norm.CPUMillicores <= 0 {
		return fmt.Errorf("cpu_millicores must be > 0, got %d", norm.CPUMillicores)
	}
	if norm.MemoryBytes <= 0 {
		return fmt.Errorf("memory_bytes must be > 0, got %d", norm.MemoryBytes)
	}
	if _, err := norm.PreferredFidelity.ToProto(); err != nil {
		return err
	}
	if !strings.HasPrefix(norm.WakeupProbePath, "/") || strings.ContainsAny(norm.WakeupProbePath, "?# \t\r\n") {
		return fmt.Errorf("invalid wakeup_probe path %q", norm.WakeupProbePath)
	}
	if norm.WakeupProbePort < 1 || norm.WakeupProbePort > 65535 {
		return fmt.Errorf("invalid wakeup_probe port %d", norm.WakeupProbePort)
	}
	if norm.WakeupProbeTimeoutSeconds < 1 || norm.WakeupProbeTimeoutSeconds > 3600 {
		return fmt.Errorf("invalid wakeup_probe timeout_seconds %d", norm.WakeupProbeTimeoutSeconds)
	}
	if !strings.HasPrefix(norm.DataMountPath, "/") || norm.DataMountPath == "/" {
		return fmt.Errorf("invalid data_mount_path %q", norm.DataMountPath)
	}
	if !strings.HasPrefix(norm.SystemInfoMountPath, "/") || norm.SystemInfoMountPath == "/" {
		return fmt.Errorf("invalid system_info_mount_path %q", norm.SystemInfoMountPath)
	}
	if norm.DataMountPath == norm.SystemInfoMountPath {
		return errors.New("data_mount_path and system_info_mount_path must differ")
	}
	if norm.GoldenEgressPolicy != nil {
		if norm.DisableGoldenSnapshot {
			return errors.New("golden_egress_policy cannot be set when disable_golden_snapshot is true")
		}
		if len(norm.GoldenEgressPolicy.GetRules()) == 0 {
			return errors.New("golden_egress_policy must contain at least one rule")
		}
	}

	env := norm.effectiveEnv()
	if len(env) > MaxEnvVars {
		return fmt.Errorf("environment has %d variables, exceeding Substrate max of %d", len(env), MaxEnvVars)
	}
	for k, v := range env {
		if k == "" || len(k) > MaxEnvNameLen {
			return fmt.Errorf("invalid env var name %q", k)
		}
		for i := 0; i < len(k); i++ {
			ch := k[i]
			if ch < 0x20 || ch > 0x7e || ch == '=' {
				return fmt.Errorf("env var name %q contains disallowed character", k)
			}
		}
		if len(v) > MaxEnvValueLen {
			return fmt.Errorf("env var %q value length %d exceeds max %d", k, len(v), MaxEnvValueLen)
		}
	}
	return nil
}

// ContentHash computes a deterministic 12-character lowercase hex SHA-256 prefix
// over the canonical template specification.
func (s TemplateSpec) ContentHash() string {
	norm := s.normalizedDefaults()
	env := norm.effectiveEnv()

	type kv struct {
		K string `json:"k"`
		V string `json:"v"`
	}
	sortedMap := func(m map[string]string) []kv {
		if len(m) == 0 {
			return nil
		}
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make([]kv, 0, len(keys))
		for _, k := range keys {
			out = append(out, kv{K: k, V: m[k]})
		}
		return out
	}

	var goldenPolicyBytes []byte
	if norm.GoldenEgressPolicy != nil {
		goldenPolicyBytes, _ = proto.MarshalOptions{Deterministic: true}.Marshal(norm.GoldenEgressPolicy)
	}

	canonical := struct {
		Atespace                  string           `json:"atespace"`
		HarnessName               string           `json:"harness_name"`
		ContainerName             string           `json:"container_name"`
		Image                     string           `json:"image"`
		Command                   []string         `json:"command,omitempty"`
		Args                      []string         `json:"args,omitempty"`
		Env                       []kv             `json:"env,omitempty"`
		CPUMillicores             int64            `json:"cpu_millicores"`
		MemoryBytes               int64            `json:"memory_bytes"`
		WorkerSelector            []kv             `json:"worker_selector,omitempty"`
		WakeupProbePath           string           `json:"wakeup_probe_path"`
		WakeupProbePort           int32            `json:"wakeup_probe_port"`
		WakeupProbeTimeoutSeconds int32            `json:"wakeup_probe_timeout_seconds"`
		PreferredFidelity         SnapshotFidelity `json:"preferred_fidelity"`
		SnapshotStorageLocation   string           `json:"snapshot_storage_location,omitempty"`
		DisableGoldenSnapshot     bool             `json:"disable_golden_snapshot,omitempty"`
		GoldenEgressPolicy        string           `json:"golden_egress_policy,omitempty"`
		IncludeMITMTrustBundle    bool             `json:"include_mitm_trust_bundle,omitempty"`
		DataMountPath             string           `json:"data_mount_path"`
		SystemInfoMountPath       string           `json:"system_info_mount_path"`
	}{
		Atespace:                  norm.Atespace,
		HarnessName:               sanitizeDNSLabelPrefix(norm.HarnessName),
		ContainerName:             norm.ContainerName,
		Image:                     norm.Image,
		Command:                   norm.Command,
		Args:                      norm.Args,
		Env:                       sortedMap(env),
		CPUMillicores:             norm.CPUMillicores,
		MemoryBytes:               norm.MemoryBytes,
		WorkerSelector:            sortedMap(norm.WorkerSelector),
		WakeupProbePath:           norm.WakeupProbePath,
		WakeupProbePort:           norm.WakeupProbePort,
		WakeupProbeTimeoutSeconds: norm.WakeupProbeTimeoutSeconds,
		PreferredFidelity:         SnapshotFidelity(strings.ToUpper(strings.TrimSpace(string(norm.PreferredFidelity)))),
		SnapshotStorageLocation:   norm.SnapshotStorageLocation,
		DisableGoldenSnapshot:     norm.DisableGoldenSnapshot,
		GoldenEgressPolicy:        hex.EncodeToString(goldenPolicyBytes),
		IncludeMITMTrustBundle:    norm.IncludeMITMTrustBundle,
		DataMountPath:             norm.DataMountPath,
		SystemInfoMountPath:       norm.SystemInfoMountPath,
	}

	b, _ := json.Marshal(canonical)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])[:12]
}

// TemplateName returns the deterministic content-addressed template name
// `<harness>-<sha12>` guaranteed to be a valid <=63-char RFC 1123 DNS label.
func (s TemplateSpec) TemplateName() string {
	prefix := sanitizeDNSLabelPrefix(s.HarnessName)
	if prefix == "" {
		prefix = DefaultContainerName
	}
	// Reserve 13 chars for "-" + 12-char hash.
	const maxPrefix = MaxDNSLabelLen - 13
	if len(prefix) > maxPrefix {
		prefix = strings.TrimRight(prefix[:maxPrefix], "-")
		if prefix == "" {
			prefix = DefaultContainerName
		}
	}
	return prefix + "-" + s.ContentHash()
}

// ToProto validates the TemplateSpec and renders a Substrate ActorTemplate proto.
func (s TemplateSpec) ToProto() (*ateapipb.ActorTemplate, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	norm := s.normalizedDefaults()
	fidelity, err := norm.PreferredFidelity.ToProto()
	if err != nil {
		return nil, err
	}

	envMap := norm.effectiveEnv()
	envKeys := make([]string, 0, len(envMap))
	for k := range envMap {
		envKeys = append(envKeys, k)
	}
	sort.Strings(envKeys)
	envVars := make([]*ateapipb.EnvVar, 0, len(envKeys))
	for _, k := range envKeys {
		envVars = append(envVars, &ateapipb.EnvVar{
			Name:  k,
			Value: envMap[k],
		})
	}

	sysInfoSources := []*ateapipb.SystemInfoDataSource{
		{
			ActorMetadata: &ateapipb.ActorMetadataDataSource{
				Items: []*ateapipb.ActorMetadataItem{
					{Field: ateapipb.ActorMetadataField_ACTOR_METADATA_FIELD_NAME, Path: "actor-name"},
					{Field: ateapipb.ActorMetadataField_ACTOR_METADATA_FIELD_ATESPACE, Path: "atespace"},
					{Field: ateapipb.ActorMetadataField_ACTOR_METADATA_FIELD_UID, Path: "actor-uid"},
				},
			},
		},
	}
	if norm.IncludeMITMTrustBundle {
		sysInfoSources = append(sysInfoSources, &ateapipb.SystemInfoDataSource{
			TrustBundle: &ateapipb.TrustBundleDataSource{
				Names: []string{TrustBundleEgressMITM, TrustBundleSystemRoots},
				Path:  "trust-bundle.pem",
			},
		})
	}

	snapshotCfg := &ateapipb.SnapshotConfig{
		PreferredFidelity: fidelity,
		StorageLocation:   norm.SnapshotStorageLocation,
	}
	if norm.DisableGoldenSnapshot {
		snapshotCfg.GoldenSnapshotConfig = &ateapipb.GoldenSnapshotConfig{
			Mode: ateapipb.GoldenSnapshotMode_GOLDEN_SNAPSHOT_MODE_DISABLED,
		}
	}

	var workerSelector *ateapipb.Selector
	if len(norm.WorkerSelector) > 0 {
		labels := make(map[string]string, len(norm.WorkerSelector))
		for k, v := range norm.WorkerSelector {
			labels[k] = v
		}
		workerSelector = &ateapipb.Selector{MatchLabels: labels}
	}

	var goldenPolicy *ateapipb.EgressPolicyTemplate
	if norm.GoldenEgressPolicy != nil {
		goldenPolicy = proto.Clone(norm.GoldenEgressPolicy).(*ateapipb.EgressPolicyTemplate)
	}

	return &ateapipb.ActorTemplate{
		Metadata: &ateapipb.ResourceMetadata{
			Atespace: norm.Atespace,
			Name:     s.TemplateName(),
		},
		WorkerSelector: workerSelector,
		Resources: &ateapipb.ResourceRequirements{
			Limits: &ateapipb.Resources{
				CpuMillicores: norm.CPUMillicores,
				MemoryBytes:   norm.MemoryBytes,
			},
		},
		SnapshotConfig:     snapshotCfg,
		GoldenEgressPolicy: goldenPolicy,
		Volumes: []*ateapipb.Volume{
			{
				Name:       "data",
				DurableDir: &ateapipb.DurableDirVolumeSource{},
			},
			{
				Name: "system-info",
				SystemInfo: &ateapipb.SystemInfoVolumeSource{
					DataSources: sysInfoSources,
				},
			},
		},
		Containers: []*ateapipb.Container{
			{
				Name:    norm.ContainerName,
				Image:   norm.Image,
				Command: append([]string(nil), norm.Command...),
				Args:    append([]string(nil), norm.Args...),
				Env:     envVars,
				WakeupProbe: &ateapipb.WakeupProbe{
					HttpGet: &ateapipb.HttpGetAction{
						Path: norm.WakeupProbePath,
						Port: norm.WakeupProbePort,
					},
					TimeoutSeconds: norm.WakeupProbeTimeoutSeconds,
				},
				VolumeMounts: []*ateapipb.VolumeMount{
					{Name: "data", MountPath: norm.DataMountPath},
					{Name: "system-info", MountPath: norm.SystemInfoMountPath},
				},
			},
		},
	}, nil
}

// WithTargetActor returns a context carrying the outgoing gRPC metadata header
// `ate-target-actor: <atespace>/<actorName>` for routing through atenet-router.
// Existing outgoing metadata (such as W3C traceparent) is preserved.
func WithTargetActor(ctx context.Context, atespace, actorName string) context.Context {
	var md metadata.MD
	if existing, ok := metadata.FromOutgoingContext(ctx); ok {
		md = existing.Copy()
	} else {
		md = metadata.New(nil)
	}
	md.Set(TargetActorHeader, atespace+"/"+actorName)
	return metadata.NewOutgoingContext(ctx, md)
}

// WithPreviewAllowed attaches `ate-preview-allowed: true` to outgoing gRPC metadata.
func WithPreviewAllowed(ctx context.Context) context.Context {
	var md metadata.MD
	if existing, ok := metadata.FromOutgoingContext(ctx); ok {
		md = existing.Copy()
	} else {
		md = metadata.New(nil)
	}
	md.Set(PreviewAllowedHeader, "true")
	return metadata.NewOutgoingContext(ctx, md)
}

func sanitizeDNSLabelPrefix(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = nonDNSLabelChars.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	return s
}

func actorInfoFromProto(a *ateapipb.Actor) *ActorInfo {
	if a == nil {
		return nil
	}
	info := &ActorInfo{
		Atespace:     a.GetMetadata().GetAtespace(),
		Name:         a.GetMetadata().GetName(),
		UID:          a.GetMetadata().GetUid(),
		TemplateName: a.GetActorTemplate().GetName(),
		State:        a.GetStatus().GetState(),
		AssignedNode: a.GetStatus().GetAssignedNode(),
		CrashMessage: a.GetStatus().GetCrash().GetMessage(),
		Raw:          a,
	}
	return info
}
