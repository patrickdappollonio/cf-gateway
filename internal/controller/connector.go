package controller

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	v1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/patrickdappollonio/cf-gateway/internal/gateway"
)

const (
	gatewayKey = "cf-gateway.dev/gateway"
	gatewayUID = "cf-gateway.dev/gateway-uid"
	readyCAs   = "cf-gateway.dev/ready-cas"
	caVolume   = "cf-gateway-ca"
	caDir      = "/etc/cf-gateway/ca"
)

func (cfg config) connectorMeta(gw *v1.Gateway) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Name: "cfg-" + string(gw.UID), Namespace: cfg.namespace,
		Labels:      map[string]string{"app.kubernetes.io/name": "cloudflared", "app.kubernetes.io/managed-by": "cf-gateway", gatewayUID: string(gw.UID)},
		Annotations: map[string]string{gatewayKey: client.ObjectKeyFromObject(gw).String()},
	}
}

func (cfg config) connectorArgs() []string {
	opts := cfg.run
	args := []string{"tunnel", "--no-autoupdate", "--metrics", "0.0.0.0:2000", "--protocol", cfg.protocol,
		"--edge-ip-version", opts.EdgeIPVersion}
	if opts.Region != "" {
		args = append(args, "--region", opts.Region)
	}
	args = append(args, "--grace-period", opts.GracePeriod, "--loglevel", opts.LogLevel)
	if opts.LogOutput == "json" {
		args = append(args, "--output", opts.LogOutput)
	}
	args = append(args, "--retries", strconv.Itoa(int(opts.Retries)))
	for _, key := range slices.Sorted(maps.Keys(opts.Tags)) {
		args = append(args, "--tag", key+"="+opts.Tags[key])
	}
	args = append(args, "run")
	if opts.PostQuantum {
		args = append(args, "--post-quantum")
	}
	for _, resolver := range opts.DNSResolverAddrs {
		args = append(args, "--dns-resolver-addrs", resolver)
	}
	return args
}

func (cfg config) connectorPod(name string) corev1.PodSpec {
	pod := cfg.pod.DeepCopy()
	pod.AutomountServiceAccountToken = new(false)
	pod.EnableServiceLinks = new(false)
	if pod.TerminationGracePeriodSeconds == nil {
		pod.TerminationGracePeriodSeconds = new(int64(45))
	}
	if pod.SecurityContext == nil {
		pod.SecurityContext = &corev1.PodSecurityContext{}
	}
	pod.SecurityContext.RunAsNonRoot = new(true)
	if pod.SecurityContext.RunAsUser == nil {
		pod.SecurityContext.RunAsUser = new(int64(65532))
	}
	pod.SecurityContext.SeccompProfile = &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}
	if len(pod.Containers) == 0 {
		pod.Containers = []corev1.Container{{Name: "cloudflared"}}
	}
	c := &pod.Containers[0]
	c.Image = cfg.image
	c.Args = cfg.connectorArgs()
	c.Env = []corev1.EnvVar{{
		Name: "TUNNEL_TOKEN",
		ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: name}, Key: "token",
		}},
	}}
	c.Ports = []corev1.ContainerPort{{Name: "metrics", ContainerPort: 2000, Protocol: corev1.ProtocolTCP}}
	c.ReadinessProbe = &corev1.Probe{
		ProbeHandler:  corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/ready", Port: intstr.FromString("metrics")}},
		PeriodSeconds: 5, TimeoutSeconds: 2,
	}
	if c.SecurityContext == nil {
		c.SecurityContext = &corev1.SecurityContext{}
	}
	c.SecurityContext.ReadOnlyRootFilesystem = new(true)
	c.SecurityContext.AllowPrivilegeEscalation = new(false)
	c.SecurityContext.Capabilities = &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}
	return *pod
}

type connectorError struct {
	kind   string
	key    client.ObjectKey
	reason string
}

func (e connectorError) Error() string {
	return fmt.Sprintf("%s %s: %s", e.kind, e.key, e.reason)
}

func connectorProblem(obj client.Object, reason string) connectorError {
	var kind string
	switch obj.(type) {
	case *corev1.Secret:
		kind = "Secret"
	case *appsv1.Deployment:
		kind = "Deployment"
	case *policyv1.PodDisruptionBudget:
		kind = "PodDisruptionBudget"
	}
	return connectorError{kind, client.ObjectKeyFromObject(obj), reason}
}

func (r *reconciler) ensureConnector(ctx context.Context, gw *v1.Gateway, token string, rollout caRollout) (bool, error) {
	cfg := r.config
	cfg.run.PostQuantum = gateway.PostQuantumEnabled(gw, cfg.run.PostQuantum)
	m := cfg.connectorMeta(gw)
	selector := &metav1.LabelSelector{MatchLabels: map[string]string{gatewayUID: string(gw.UID)}}
	secret := &corev1.Secret{ObjectMeta: *m.DeepCopy(), Type: corev1.SecretTypeOpaque, Data: map[string][]byte{"token": []byte(token)}}
	pdb := &policyv1.PodDisruptionBudget{ObjectMeta: *m.DeepCopy(), Spec: policyv1.PodDisruptionBudgetSpec{
		Selector: selector, MinAvailable: new(intstr.FromInt32(min(1, cfg.replicas-1))),
	}}
	d := &appsv1.Deployment{ObjectMeta: m, Spec: appsv1.DeploymentSpec{
		Replicas: new(cfg.replicas), Selector: selector, Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: maps.Clone(m.Labels),
				Annotations: map[string]string{gatewayKey: m.Annotations[gatewayKey], "cf-gateway.dev/token-hash": fmt.Sprintf("%x", sha256.Sum256([]byte(token)))}},
			Spec: cfg.connectorPod(m.Name),
		},
	}}
	d.Spec.Template.Labels["app.kubernetes.io/instance"] = cfg.release
	resources := []struct {
		current, desired client.Object
		missing          bool
	}{
		{current: &corev1.Secret{}, desired: secret},
		{current: &policyv1.PodDisruptionBudget{}, desired: pdb},
	}
	for i := range resources {
		item := &resources[i]
		key := client.ObjectKeyFromObject(item.desired)
		err := r.reader.Get(ctx, key, item.current)
		if apierrors.IsNotFound(err) {
			item.missing = true
			continue
		}
		if err != nil {
			return false, r.logObjectError(ctx, "get", item.desired, err)
		}
		if !owned(item.current, item.desired) {
			return false, connectorProblem(item.desired, "ownership conflict")
		}
		if !item.current.GetDeletionTimestamp().IsZero() {
			return false, connectorProblem(item.desired, "terminating")
		}
	}
	revision, err := r.mountConnectorCAs(ctx, d, rollout)
	if err != nil {
		return false, err
	}
	for _, item := range resources {
		if item.missing {
			if err := r.Create(ctx, item.desired); err != nil {
				return false, r.logObjectError(ctx, "create", item.desired, err)
			}
			continue
		}
		if _, err := r.updateConnector(ctx, item.current, item.desired); err != nil {
			return false, err
		}
	}
	if rollout.current == nil {
		return false, r.logObjectError(ctx, "create", d, r.Create(ctx, d))
	}
	if changed, err := r.updateConnector(ctx, rollout.current, d); err != nil || changed {
		return false, err
	}
	if !rollout.usesCARevision(revision) {
		return false, nil
	}
	if rollout.complete && slices.ContainsFunc(rollout.revisions, func(s *corev1.Secret) bool { return s.Name != revision }) {
		if stable, err := r.pruneUnusedCAs(ctx, m, rollout); err != nil || !stable {
			return false, err
		}
	}
	caReady := len(rollout.bundles) == 0 || rollout.complete && len(rollout.deployed) == len(rollout.bundles)
	if !caReady || !connectorReady(rollout.current) {
		return false, nil
	}
	var latest appsv1.Deployment
	key := client.ObjectKeyFromObject(d)
	if err := r.reader.Get(ctx, key, &latest); err != nil {
		return false, r.logResourceError(ctx, "get", &latest, key, err)
	}
	return latest.UID == rollout.current.UID && latest.Generation == rollout.current.Generation &&
		owned(&latest, d) && latest.DeletionTimestamp.IsZero() && connectorReady(&latest), nil
}

func connectorReady(d *appsv1.Deployment) bool {
	status := d.Status
	return status.ObservedGeneration >= d.Generation && status.AvailableReplicas > 0 &&
		d.Spec.Replicas != nil && status.UpdatedReplicas == *d.Spec.Replicas && status.Replicas == status.UpdatedReplicas
}

func owned(current, desired metav1.Object) bool {
	return current.GetLabels()[gatewayUID] == desired.GetLabels()[gatewayUID] &&
		current.GetLabels()["app.kubernetes.io/managed-by"] == "cf-gateway" &&
		current.GetAnnotations()[gatewayKey] == desired.GetAnnotations()[gatewayKey] &&
		len(current.GetOwnerReferences()) == 0
}

func (r *reconciler) updateConnector(ctx context.Context, current, desired client.Object) (bool, error) {
	switch next := desired.(type) {
	case *corev1.Secret:
		existing := current.(*corev1.Secret)
		if existing.Type != corev1.SecretTypeOpaque {
			return false, connectorProblem(next, "unexpected Secret type")
		}
		if equality.Semantic.DeepEqual(existing.Data, next.Data) {
			return false, nil
		}
		existing.Data = next.Data
	case *policyv1.PodDisruptionBudget:
		existing := current.(*policyv1.PodDisruptionBudget)
		if equality.Semantic.DeepEqual(existing.Spec, next.Spec) {
			return false, nil
		}
		existing.Spec = next.Spec
	case *appsv1.Deployment:
		existing := current.(*appsv1.Deployment)
		if equality.Semantic.DeepEqual(existing.Spec, next.Spec) {
			return false, nil
		}
		// Admission may default PodSpec fields that are absent from the template.
		trial := existing.DeepCopy()
		trial.Spec = next.Spec
		if err := r.Update(ctx, trial, client.DryRunAll); err != nil {
			return false, r.logObjectError(ctx, "dry-run update", trial, err)
		}
		if equality.Semantic.DeepEqual(existing.Spec, trial.Spec) {
			return false, nil
		}
		existing.Spec = next.Spec
	}
	return true, r.logObjectError(ctx, "update", current, r.Update(ctx, current))
}

func (r *reconciler) stopConnector(ctx context.Context, gw *v1.Gateway) (bool, error) {
	m := r.config.connectorMeta(gw)
	key := client.ObjectKey{Namespace: m.Namespace, Name: m.Name}
	for _, obj := range []client.Object{&appsv1.Deployment{}, &corev1.Secret{}, &policyv1.PodDisruptionBudget{}} {
		err := r.reader.Get(ctx, key, obj)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return false, r.logResourceError(ctx, "get", obj, key, err)
		}
		if !owned(obj, &m) {
			if obj.GetLabels()[gatewayUID] == m.Labels[gatewayUID] || obj.GetAnnotations()[gatewayKey] == m.Annotations[gatewayKey] {
				return false, connectorProblem(obj, "ownership conflict: verify and restore Gateway ownership metadata before cleanup")
			}
			continue
		}
		if !obj.GetDeletionTimestamp().IsZero() {
			return false, nil
		}
		guard := client.Preconditions{UID: new(obj.GetUID()), ResourceVersion: new(obj.GetResourceVersion())}
		if err := r.Delete(ctx, obj, guard, client.PropagationPolicy(metav1.DeletePropagationForeground)); err != nil {
			return false, r.logObjectError(ctx, "delete", obj, client.IgnoreNotFound(err))
		}
		if _, ok := obj.(*appsv1.Deployment); ok {
			return false, nil
		}
		if err := r.reader.Get(ctx, key, obj); !apierrors.IsNotFound(err) {
			return false, r.logResourceError(ctx, "get", obj, key, err)
		}
	}
	revisions, err := r.caRevisions(ctx, m)
	if err != nil || len(revisions) == 0 {
		return err == nil, err
	}
	pods, sets, err := r.connectorWorkloads(ctx, m)
	if err != nil || len(pods) > 0 || len(sets) > 0 {
		return false, err
	}
	return r.collectCAs(ctx, revisions, nil)
}

func hasStrictRoute(s gateway.Snapshot) bool {
	for i := range s.HTTPRoutes {
		if s.HTTPRoutes[i].Annotations[gateway.RequirePostQuantumAnnotation] == "true" {
			return true
		}
	}
	for i := range s.TCPRoutes {
		if s.TCPRoutes[i].Annotations[gateway.RequirePostQuantumAnnotation] == "true" {
			return true
		}
	}
	return false
}

func (r *reconciler) postQuantumPending(ctx context.Context, gw *v1.Gateway, current *appsv1.Deployment) (bool, error) {
	strict := func(spec *corev1.PodSpec) bool {
		return slices.ContainsFunc(spec.Containers, func(c corev1.Container) bool {
			return c.Name == "cloudflared" && slices.Contains(c.Args, "--post-quantum")
		})
	}
	if current != nil && !strict(&current.Spec.Template.Spec) {
		return true, nil
	}
	pods, sets, err := r.connectorWorkloads(ctx, r.config.connectorMeta(gw))
	if err != nil {
		return true, err
	}
	for i := range sets {
		if !strict(&sets[i].Spec.Template.Spec) {
			return true, nil
		}
	}
	for i := range pods {
		if !strict(&pods[i].Spec) {
			return true, nil
		}
	}
	return false, nil
}
