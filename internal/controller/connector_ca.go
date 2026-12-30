package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/pem"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	v1 "sigs.k8s.io/gateway-api/apis/v1"
)

const (
	caUID      = "cf-gateway.dev/ca-uid"
	caRevision = "cf-gateway.dev/ca-revision"
)

var caFilename = regexp.MustCompile(`^[0-9a-f]{64}\.crt$`)

type caRollout struct {
	current   *appsv1.Deployment
	bundles   map[string][]byte
	revisions []*corev1.Secret
	deployed  map[string]bool
	complete  bool
}

func overlapsCA(m corev1.VolumeMount) bool {
	mount := strings.TrimSuffix(path.Clean(m.MountPath), "/") + "/"
	return m.Name == caVolume || strings.HasPrefix(mount, caDir+"/") || strings.HasPrefix(caDir+"/", mount)
}

func caKey(data []byte) string { return fmt.Sprintf("%x.crt", sha256.Sum256(data)) }

func revisionID(items []corev1.KeyToPath) string {
	h := sha256.New()
	for _, item := range items {
		fmt.Fprintf(h, "%s=%s\n", item.Path, item.Key)
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func (r *reconciler) mountConnectorCAs(ctx context.Context, d *appsv1.Deployment, rollout caRollout) (string, error) {
	if len(rollout.bundles) == 0 {
		return "", nil
	}
	pod := &d.Spec.Template.Spec
	for _, v := range pod.Volumes {
		if v.Name == caVolume {
			return "", connectorProblem(d, "CA volume name conflict")
		}
	}
	c := &pod.Containers[0]
	if slices.ContainsFunc(c.VolumeMounts, overlapsCA) {
		return "", connectorProblem(d, "CA volume mount conflict")
	}
	source := &corev1.SecretVolumeSource{}
	data := map[string][]byte{}
	for _, file := range slices.Sorted(maps.Keys(rollout.bundles)) {
		if !caFilename.MatchString(file) {
			return "", connectorProblem(d, "invalid CA bundle filename")
		}
		b := rollout.bundles[file]
		key := caKey(b)
		data[key] = b
		source.Items = append(source.Items, corev1.KeyToPath{Key: key, Path: file})
	}
	revision, err := r.ensureCARevision(ctx, d, rollout, source.Items, data)
	if err != nil {
		return "", err
	}
	source.SecretName = revision.Name
	d.Spec.Template.Annotations[caUID] = string(revision.UID)
	pod.Volumes = append(pod.Volumes, corev1.Volume{Name: caVolume, VolumeSource: corev1.VolumeSource{Secret: source}})
	c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: caVolume, MountPath: caDir, ReadOnly: true})
	return revision.Name, nil
}

func immutableCA(s *corev1.Secret) bool {
	return s.UID != "" && s.DeletionTimestamp.IsZero() && s.Type == corev1.SecretTypeOpaque && s.Immutable != nil && *s.Immutable
}

func (r *reconciler) ensureCARevision(ctx context.Context, d *appsv1.Deployment, rollout caRollout, items []corev1.KeyToPath, data map[string][]byte) (*corev1.Secret, error) {
	id := revisionID(items)
	confirmed := strings.Join(slices.Sorted(maps.Keys(rollout.deployed)), ",")
	for _, s := range rollout.revisions {
		if !immutableCA(s) || s.Annotations[caRevision] != id || !maps.EqualFunc(s.Data, data, bytes.Equal) {
			continue
		}
		if s.Annotations[readyCAs] != confirmed {
			s.Annotations[readyCAs] = confirmed
			if err := r.Update(ctx, s); err != nil {
				return nil, r.logObjectError(ctx, "update", s, err)
			}
		}
		return s, nil
	}
	if len(rollout.revisions) > 0 {
		stable, err := r.pruneUnusedCAs(ctx, d.ObjectMeta, rollout)
		if err != nil {
			return nil, err
		}
		if !stable {
			return nil, connectorProblem(d, "workloads changed during CA reconciliation")
		}
	}
	s := &corev1.Secret{ObjectMeta: *d.ObjectMeta.DeepCopy(), Type: corev1.SecretTypeOpaque, Immutable: new(true), Data: data}
	s.Name, s.GenerateName = "", d.Name+"-ca-"+id[:12]+"-"
	s.Labels[caRevision] = "true"
	s.Annotations[caRevision] = id
	s.Annotations[readyCAs] = confirmed
	if err := r.Create(ctx, s); err != nil {
		return nil, r.logObjectError(ctx, "create", s, err)
	}
	if !immutableCA(s) || !owned(s, d) || s.Labels[caRevision] != "true" || s.Annotations[caRevision] != id || !maps.EqualFunc(s.Data, data, bytes.Equal) {
		return nil, connectorProblem(s, "invalid CA revision")
	}
	return s, nil
}

func (r *reconciler) caRevisions(ctx context.Context, m metav1.ObjectMeta) ([]*corev1.Secret, error) {
	var list corev1.SecretList
	err := r.reader.List(ctx, &list, client.InNamespace(m.Namespace), client.MatchingLabels{gatewayUID: m.Labels[gatewayUID], caRevision: "true"})
	if err != nil {
		return nil, r.logResourceError(ctx, "list", &list, client.ObjectKey{Namespace: m.Namespace, Name: "*"}, err)
	}
	var revisions []*corev1.Secret
	for i := range list.Items {
		s := &list.Items[i]
		if owned(s, &m) && strings.HasPrefix(s.Name, m.Name+"-ca-") {
			revisions = append(revisions, s)
		}
	}
	return revisions, nil
}

func (rollout caRollout) usesCARevision(name string) bool {
	template := &rollout.current.Spec.Template
	if name == "" {
		return template.Annotations[caUID] == "" && !slices.ContainsFunc(template.Spec.Volumes, func(v corev1.Volume) bool { return v.Name == caVolume })
	}
	s, _ := rollout.projection(template)
	return s != nil && s.Name == name
}

func (r *reconciler) pruneUnusedCAs(ctx context.Context, m metav1.ObjectMeta, rollout caRollout) (bool, error) {
	var latest appsv1.Deployment
	key := client.ObjectKey{Name: m.Name, Namespace: m.Namespace}
	err := r.reader.Get(ctx, key, &latest)
	if err != nil && !apierrors.IsNotFound(err) {
		return false, r.logResourceError(ctx, "get", &latest, key, err)
	}
	if (rollout.current == nil) != apierrors.IsNotFound(err) {
		return false, nil
	}
	if rollout.current != nil && (latest.UID != rollout.current.UID || latest.ResourceVersion != rollout.current.ResourceVersion) {
		return false, nil
	}
	pods, sets, err := r.connectorWorkloads(ctx, m)
	if err != nil {
		return false, err
	}
	if rollout.complete {
		rollout.current = &latest
		rollout.observe(pods, sets, r.config.replicas)
		if !rollout.complete {
			return false, nil
		}
	}
	keep := map[string]bool{}
	protect := func(spec *corev1.PodSpec) {
		for _, v := range spec.Volumes {
			if v.Secret != nil {
				keep[v.Secret.SecretName] = true
			}
		}
	}
	protect(&latest.Spec.Template.Spec)
	for i := range sets {
		protect(&sets[i].Spec.Template.Spec)
	}
	for i := range pods {
		protect(&pods[i].Spec)
	}
	_, err = r.collectCAs(ctx, rollout.revisions, keep)
	return err == nil, err
}

func (r *reconciler) collectCAs(ctx context.Context, revisions []*corev1.Secret, keep map[string]bool) (bool, error) {
	done := true
	for _, s := range revisions {
		if keep[s.Name] {
			continue
		}
		if !s.DeletionTimestamp.IsZero() {
			done = false
			continue
		}
		guard := client.Preconditions{UID: new(s.UID), ResourceVersion: new(s.ResourceVersion)}
		if err := r.Delete(ctx, s, guard); client.IgnoreNotFound(err) != nil {
			return false, r.logObjectError(ctx, "delete", s, err)
		}
		if len(s.Finalizers) > 0 {
			done = false
		}
	}
	return done, nil
}

func (r *reconciler) connectorWorkloads(ctx context.Context, m metav1.ObjectMeta) ([]corev1.Pod, []appsv1.ReplicaSet, error) {
	var pods corev1.PodList
	var sets appsv1.ReplicaSetList
	for _, list := range []client.ObjectList{&sets, &pods} {
		if err := r.reader.List(ctx, list, client.InNamespace(m.Namespace), client.MatchingLabels{gatewayUID: m.Labels[gatewayUID]}); err != nil {
			return nil, nil, r.logResourceError(ctx, "list", list, client.ObjectKey{Namespace: m.Namespace, Name: "*"}, err)
		}
	}
	active := slices.DeleteFunc(sets.Items, func(rs appsv1.ReplicaSet) bool {
		return rs.Spec.Replicas != nil && *rs.Spec.Replicas == 0 && rs.Status.Replicas == 0
	})
	live := slices.DeleteFunc(pods.Items, func(p corev1.Pod) bool {
		return p.Status.Phase == corev1.PodFailed || p.Status.Phase == corev1.PodSucceeded
	})
	return live, active, nil
}

func (r *reconciler) caState(ctx context.Context, gw *v1.Gateway) (caRollout, error) {
	m := r.config.connectorMeta(gw)
	var d appsv1.Deployment
	key := client.ObjectKey{Name: m.Name, Namespace: m.Namespace}
	err := r.reader.Get(ctx, key, &d)
	if err != nil && !apierrors.IsNotFound(err) {
		return caRollout{}, r.logResourceError(ctx, "get", &d, key, err)
	}
	var rollout caRollout
	if err == nil {
		if !owned(&d, &m) {
			return caRollout{}, connectorProblem(&d, "ownership conflict")
		}
		if !d.DeletionTimestamp.IsZero() {
			return caRollout{}, connectorProblem(&d, "terminating")
		}
		rollout.current = &d
	}
	rollout.revisions, err = r.caRevisions(ctx, m)
	return rollout, err
}

func (rollout *caRollout) preferred() map[string][]byte {
	if rollout.current == nil {
		return nil
	}
	s, source := rollout.projection(&rollout.current.Spec.Template)
	if s == nil {
		return nil
	}
	return projectedCAs(s.Data, source.Items)
}

func (r *reconciler) observeCAs(ctx context.Context, rollout caRollout, bundles map[string][]byte) (caRollout, error) {
	rollout.bundles = bundles
	if rollout.current == nil || len(rollout.revisions) == 0 {
		return rollout, nil
	}
	m := rollout.current.ObjectMeta
	pods, sets, err := r.connectorWorkloads(ctx, m)
	if err != nil {
		return caRollout{}, err
	}
	rollout.observe(pods, sets, r.config.replicas)
	return rollout, nil
}

func (rollout *caRollout) observe(pods []corev1.Pod, sets []appsv1.ReplicaSet, desired int32) {
	d := rollout.current
	template := &d.Spec.Template
	uid := template.Annotations[caUID]
	rollout.complete = connectorReady(d) && *d.Spec.Replicas == desired && d.Status.AvailableReplicas == desired && len(pods) == int(desired) &&
		(d.Status.TerminatingReplicas == nil || *d.Status.TerminatingReplicas == 0)
	active := []*corev1.PodTemplateSpec{template}
	for i := range sets {
		active = append(active, &sets[i].Spec.Template)
	}
	for i := range pods {
		p := &pods[i]
		if !p.DeletionTimestamp.IsZero() || !slices.ContainsFunc(p.Status.Conditions, func(c corev1.PodCondition) bool { return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue }) {
			rollout.complete = false
		}
		active = append(active, &corev1.PodTemplateSpec{ObjectMeta: p.ObjectMeta, Spec: p.Spec})
	}
	files := map[string]bool{}
	for file := range rollout.bundles {
		files[file] = true
	}
	confirmed := map[string]bool{}
	checked := map[*corev1.Secret]bool{}
	for _, t := range active {
		if t.Annotations[caUID] != uid {
			rollout.complete = false
		}
		if len(rollout.bundles) == 0 {
			if slices.ContainsFunc(t.Spec.Volumes, func(v corev1.Volume) bool { return v.Name == caVolume }) {
				rollout.complete = false
			}
			continue
		}
		s, src := rollout.projection(t)
		if s == nil {
			rollout.complete = false
			return
		}
		if checked[s] {
			continue
		}
		checked[s] = true
		if t == template {
			for file := range strings.SplitSeq(s.Annotations[readyCAs], ",") {
				confirmed[file] = true
			}
		}
		projected := projectedCAs(s.Data, src.Items)
		if projected == nil {
			rollout.complete = false
			return
		}
		for file := range files {
			if !caSubset(projected[file], rollout.bundles[file]) {
				delete(files, file)
			}
		}
	}
	if !rollout.complete {
		for file := range files {
			if !confirmed[file] {
				delete(files, file)
			}
		}
	}
	rollout.deployed = files
}

func (rollout *caRollout) projection(t *corev1.PodTemplateSpec) (*corev1.Secret, *corev1.SecretVolumeSource) {
	mounted := false
	for _, c := range t.Spec.Containers {
		if c.Name != "cloudflared" {
			continue
		}
		for _, m := range c.VolumeMounts {
			if !overlapsCA(m) {
				continue
			}
			if mounted || m.Name != caVolume || m.MountPath != caDir || !m.ReadOnly || m.SubPath != "" || m.SubPathExpr != "" {
				return nil, nil
			}
			mounted = true
		}
	}
	var src *corev1.SecretVolumeSource
	for _, v := range t.Spec.Volumes {
		if v.Name == caVolume {
			src = v.Secret
		}
	}
	if !mounted || src == nil || src.Optional != nil && *src.Optional {
		return nil, nil
	}
	for _, item := range src.Items {
		mode := item.Mode
		if mode == nil {
			mode = src.DefaultMode
		}
		if mode != nil && *mode&0004 == 0 {
			return nil, nil
		}
	}
	for _, s := range rollout.revisions {
		if s.Name != src.SecretName || !immutableCA(s) || string(s.UID) != t.Annotations[caUID] || s.Annotations[caRevision] != revisionID(src.Items) {
			continue
		}
		return s, src
	}
	return nil, nil
}

func projectedCAs(data map[string][]byte, items []corev1.KeyToPath) map[string][]byte {
	projected := make(map[string][]byte, len(items))
	referenced := make(map[string]bool, len(data))
	for _, item := range items {
		if !caFilename.MatchString(item.Path) || projected[item.Path] != nil || len(data[item.Key]) == 0 {
			return nil
		}
		projected[item.Path] = data[item.Key]
		referenced[item.Key] = true
	}
	for key, b := range data {
		if !referenced[key] || caKey(b) != key {
			return nil
		}
	}
	return projected
}

// Both sides use canonical PEM. Only certificates present in the freshly validated bundle are trusted.
func caSubset(actual, desired []byte) bool {
	if len(actual) == 0 {
		return false
	}
	if bytes.Equal(actual, desired) {
		return true
	}
	allowed := map[string]bool{}
	for len(desired) > 0 {
		block, rest := pem.Decode(desired)
		if block == nil {
			return false
		}
		allowed[string(block.Bytes)] = true
		desired = rest
	}
	for len(actual) > 0 {
		block, rest := pem.Decode(actual)
		if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) != 0 || !allowed[string(block.Bytes)] || !bytes.Equal(actual[:len(actual)-len(rest)], pem.EncodeToMemory(block)) {
			return false
		}
		actual = rest
	}
	return true
}
