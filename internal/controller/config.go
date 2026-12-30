package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	kjson "sigs.k8s.io/json"

	"github.com/patrickdappollonio/cf-gateway/internal/cloudflare"
	"github.com/patrickdappollonio/cf-gateway/internal/gateway"
)

type config struct {
	namespace, class, domain string
	image, protocol          string
	replicas                 int32
	release                  string
	pod                      corev1.PodSpec
	run                      runOptions
}

func loadConfig() (config, *cloudflare.Client, error) {
	cfg := config{
		release:   os.Getenv("RELEASE_NAME"),
		namespace: os.Getenv("POD_NAMESPACE"), class: os.Getenv("GATEWAY_CLASS"), domain: strings.TrimSuffix(os.Getenv("CLUSTER_DOMAIN"), "."),
		image: strings.TrimSpace(os.Getenv("CLOUDFLARED_IMAGE")), protocol: os.Getenv("CLOUDFLARED_PROTOCOL"),
	}
	switch {
	case cfg.release == "" || len(validation.IsValidLabelValue(cfg.release)) > 0:
		return config{}, nil, errors.New("invalid RELEASE_NAME")
	case len(validation.IsDNS1123Label(cfg.namespace)) > 0:
		return config{}, nil, errors.New("invalid POD_NAMESPACE")
	case len(validation.IsDNS1123Subdomain(cfg.class)) > 0:
		return config{}, nil, errors.New("invalid GATEWAY_CLASS")
	case !gateway.ValidClusterDomain(cfg.domain):
		return config{}, nil, errors.New("invalid CLUSTER_DOMAIN")
	case cfg.image == "":
		return config{}, nil, errors.New("CLOUDFLARED_IMAGE is empty")
	case cfg.protocol != "auto" && cfg.protocol != "quic" && cfg.protocol != "http2":
		return config{}, nil, errors.New("invalid CLOUDFLARED_PROTOCOL")
	}
	replicas, err := strconv.ParseInt(os.Getenv("CLOUDFLARED_REPLICAS"), 10, 32)
	if err != nil || replicas < 1 {
		return config{}, nil, errors.New("invalid CLOUDFLARED_REPLICAS")
	}
	cfg.replicas = int32(replicas)
	cfg.run, err = parseRunOptions(os.Getenv("CLOUDFLARED_RUN"))
	if err != nil {
		return config{}, nil, err
	}
	cfg.pod, err = podOverrides(os.Getenv("CLOUDFLARED_POD_SPEC"))
	if err != nil {
		return config{}, nil, err
	}

	var zones map[string]string
	if err := json.Unmarshal([]byte(os.Getenv("CF_ZONES")), &zones); err != nil || zones == nil {
		return config{}, nil, errors.New("CF_ZONES must be a JSON object")
	}
	provider, err := cloudflare.New(os.Getenv("CF_API_TOKEN"), os.Getenv("CF_ACCOUNT_ID"), zones)
	if err != nil {
		return config{}, nil, err
	}
	return cfg, provider, nil
}

type runOptions struct {
	PostQuantum      bool              `json:"postQuantum"`
	EdgeIPVersion    string            `json:"edgeIPVersion"`
	Region           string            `json:"region"`
	GracePeriod      string            `json:"gracePeriod"`
	Retries          uint8             `json:"retries"`
	LogLevel         string            `json:"logLevel"`
	LogOutput        string            `json:"logOutput"`
	DNSResolverAddrs []string          `json:"dnsResolverAddrs"`
	Tags             map[string]string `json:"tags"`
}

var tagPart = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)

// Three minutes is 180000000000ns or 180000ms. Larger integer parts
// can overflow the sum in time.ParseDuration before the range check.
var oversizedDurationPart = regexp.MustCompile(`(^|[^0-9.])0*[1-9]([0-9]{12}|[0-9]{6,}([.][0-9]*)?[mhs])`)

func defaultRunOptions() runOptions {
	return runOptions{
		PostQuantum: true, EdgeIPVersion: "4", GracePeriod: "30s",
		Retries: 5, LogLevel: "info", LogOutput: "default",
	}
}

func runField(path string) string {
	if i := strings.IndexAny(path, ".["); i >= 0 {
		path = path[:i]
	}
	switch path {
	case "postQuantum", "edgeIPVersion", "region", "gracePeriod", "retries", "logLevel", "logOutput", "dnsResolverAddrs", "tags":
		return path
	}
	return ""
}

func parseRunOptions(raw string) (runOptions, error) {
	opts := defaultRunOptions()
	if raw == "" {
		return opts, nil
	}
	data := []byte(raw)
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		if ok, offset := kjson.SyntaxErrorOffset(err); ok {
			return runOptions{}, fmt.Errorf("invalid CLOUDFLARED_RUN JSON at byte %d", offset)
		}
		return runOptions{}, errors.New("CLOUDFLARED_RUN must be a JSON object")
	}
	for key, value := range fields {
		if key == "" || runField(key) != key {
			return runOptions{}, errors.New("invalid CLOUDFLARED_RUN unknown field")
		}
		// JSON null silently preserves scalar defaults, including postQuantum.
		if string(value) == "null" {
			return runOptions{}, fmt.Errorf("CLOUDFLARED_RUN %s cannot be null", key)
		}
	}
	violations, err := kjson.UnmarshalStrict(data, &opts)
	if err != nil {
		// The strict decoder's type errors are private. encoding/json exposes the struct field.
		if e, ok := errors.AsType[*json.UnmarshalTypeError](json.Unmarshal(data, &runOptions{})); ok {
			if field := runField(e.Field); field != "" {
				return runOptions{}, fmt.Errorf("invalid CLOUDFLARED_RUN type or range for %s", field)
			}
		}
		return runOptions{}, errors.New("invalid CLOUDFLARED_RUN field type or range")
	}
	if len(violations) > 0 {
		path := violations[0].(kjson.FieldError).FieldPath()
		if field := runField(path); field != "" && field == path {
			return runOptions{}, fmt.Errorf("invalid CLOUDFLARED_RUN duplicate %s field", field)
		}
		if strings.HasPrefix(path, "tags.") {
			return runOptions{}, errors.New("invalid CLOUDFLARED_RUN unknown or duplicate tags field")
		}
		return runOptions{}, errors.New("invalid CLOUDFLARED_RUN unknown field")
	}
	duration, err := time.ParseDuration(opts.GracePeriod)
	switch {
	case err != nil || duration <= 0 || duration > 3*time.Minute || oversizedDurationPart.MatchString(opts.GracePeriod):
		return runOptions{}, errors.New("CLOUDFLARED_RUN gracePeriod must be a positive Go duration up to 3m")
	case len(opts.DNSResolverAddrs) > 10:
		return runOptions{}, errors.New("CLOUDFLARED_RUN dnsResolverAddrs accepts at most 10 addresses")
	case opts.EdgeIPVersion != "auto" && opts.EdgeIPVersion != "4" && opts.EdgeIPVersion != "6":
		return runOptions{}, errors.New("invalid CLOUDFLARED_RUN edgeIPVersion")
	case opts.Region != "" && opts.Region != "us":
		return runOptions{}, errors.New("invalid CLOUDFLARED_RUN region")
	case !slices.Contains([]string{"debug", "info", "warn", "error", "fatal"}, opts.LogLevel):
		return runOptions{}, errors.New("invalid CLOUDFLARED_RUN logLevel")
	case opts.LogOutput != "default" && opts.LogOutput != "json":
		return runOptions{}, errors.New("invalid CLOUDFLARED_RUN logOutput")
	}
	for _, resolver := range opts.DNSResolverAddrs {
		addr, err := netip.ParseAddrPort(resolver)
		if err != nil || addr.Port() == 0 || addr.Addr().Zone() != "" {
			return runOptions{}, errors.New("invalid CLOUDFLARED_RUN dnsResolverAddrs")
		}
	}
	for key, value := range opts.Tags {
		if !tagPart.MatchString(key) || !tagPart.MatchString(value) {
			return runOptions{}, errors.New("invalid CLOUDFLARED_RUN tags")
		}
	}
	return opts, nil
}

func podOverrides(raw string) (corev1.PodSpec, error) {
	if raw == "" {
		return corev1.PodSpec{}, nil
	}
	var spec corev1.PodSpec
	var fields map[string]json.RawMessage
	violations, err := kjson.UnmarshalStrict([]byte(raw), &spec)
	if err != nil || len(violations) > 0 || json.Unmarshal([]byte(raw), &fields) != nil || fields == nil {
		return corev1.PodSpec{}, errors.New("invalid CLOUDFLARED_POD_SPEC")
	}
	for key := range fields {
		switch key {
		case "affinity", "nodeSelector", "tolerations", "priorityClassName", "topologySpreadConstraints",
			"imagePullSecrets", "terminationGracePeriodSeconds", "containers", "securityContext", "runtimeClassName":
		default:
			return corev1.PodSpec{}, errors.New("unsupported CLOUDFLARED_POD_SPEC field")
		}
	}
	if sc := spec.SecurityContext; sc != nil {
		if unsafeIdentity(sc.RunAsNonRoot, sc.RunAsUser, sc.SeccompProfile) ||
			sc.WindowsOptions != nil || len(sc.Sysctls) > 0 ||
			sc.SELinuxOptions != nil ||
			sc.AppArmorProfile != nil {
			return corev1.PodSpec{}, errors.New("unsafe cloudflared pod security context")
		}
	}
	if len(spec.Containers) == 0 {
		return spec, nil
	}
	var containers []map[string]json.RawMessage
	if json.Unmarshal(fields["containers"], &containers) != nil || len(containers) != 1 || spec.Containers[0].Name != "cloudflared" {
		return corev1.PodSpec{}, errors.New("only the cloudflared container can be configured")
	}
	for key := range containers[0] {
		switch key {
		case "name", "resources", "imagePullPolicy", "securityContext":
		default:
			return corev1.PodSpec{}, errors.New("unsupported cloudflared container field")
		}
	}
	switch spec.Containers[0].ImagePullPolicy {
	case "", corev1.PullAlways, corev1.PullIfNotPresent, corev1.PullNever:
	default:
		return corev1.PodSpec{}, errors.New("invalid cloudflared imagePullPolicy")
	}
	if sc := spec.Containers[0].SecurityContext; sc != nil {
		if unsafeIdentity(sc.RunAsNonRoot, sc.RunAsUser, sc.SeccompProfile) ||
			sc.Privileged != nil && *sc.Privileged ||
			sc.AllowPrivilegeEscalation != nil && *sc.AllowPrivilegeEscalation ||
			sc.ReadOnlyRootFilesystem != nil && !*sc.ReadOnlyRootFilesystem ||
			sc.Capabilities != nil && len(sc.Capabilities.Add) > 0 ||
			sc.WindowsOptions != nil ||
			sc.SELinuxOptions != nil ||
			sc.AppArmorProfile != nil ||
			sc.ProcMount != nil {
			return corev1.PodSpec{}, errors.New("unsafe cloudflared container security context")
		}
	}
	return spec, nil
}

func unsafeIdentity(nonRoot *bool, user *int64, profile *corev1.SeccompProfile) bool {
	return (nonRoot != nil && !*nonRoot) || (user != nil && *user <= 0) || (profile != nil && profile.Type != corev1.SeccompProfileTypeRuntimeDefault)
}
