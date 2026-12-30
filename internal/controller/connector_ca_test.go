package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	v1 "sigs.k8s.io/gateway-api/apis/v1"
)

func (r *reconciler) connectorCAs(ctx context.Context, gw *v1.Gateway, bundles map[string][]byte) (caRollout, error) {
	rollout, err := r.caState(ctx, gw)
	if err != nil {
		return caRollout{}, err
	}
	return r.observeCAs(ctx, rollout, bundles)
}

func TestConnectorCABundleRollout(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{Create: assignSecretUID}).Build()
	cfg := config{namespace: "ctrl", replicas: 2, pod: corev1.PodSpec{
		NodeSelector: map[string]string{"role": "edge"},
		Volumes:      []corev1.Volume{{Name: "extra", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
		Containers: []corev1.Container{{Name: "cloudflared", ImagePullPolicy: corev1.PullAlways,
			VolumeMounts: []corev1.VolumeMount{{Name: "extra", MountPath: "/tmp"}}}},
	}}
	r := reconciler{Client: c, reader: c, config: cfg}
	gw := &v1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "team", UID: "1234"}}
	key := client.ObjectKey{Namespace: "ctrl", Name: "cfg-1234"}
	base := cfg.connectorPod(key.Name)
	reconcile := func(bundles map[string][]byte, wantReady bool) *appsv1.Deployment {
		t.Helper()
		if ready, err := r.syncTestConnector(ctx, gw, "private", bundles); err != nil || ready != wantReady {
			t.Fatalf("ready = %t, want %t, error = %v", ready, wantReady, err)
		}
		var secret corev1.Secret
		if err := c.Get(ctx, key, &secret); err != nil {
			t.Fatal(err)
		}
		want := map[string][]byte{"token": []byte("private")}
		if !equality.Semantic.DeepEqual(secret.Data, want) {
			t.Fatalf("unexpected Secret data keys %v, want %v", slices.Sorted(maps.Keys(secret.Data)), slices.Sorted(maps.Keys(want)))
		}
		var d appsv1.Deployment
		if err := c.Get(ctx, key, &d); err != nil {
			t.Fatal(err)
		}
		pod := d.Spec.Template.Spec.DeepCopy()
		if len(bundles) > 0 {
			mounts := pod.Containers[0].VolumeMounts
			if len(pod.Volumes) != 2 || len(mounts) != 2 {
				t.Fatalf("volumes = %v, mounts = %v", pod.Volumes, mounts)
			}
			volume := pod.Volumes[1]
			if mounts[1].Name != volume.Name || mounts[1].MountPath != "/etc/cf-gateway/ca" || !mounts[1].ReadOnly {
				t.Fatalf("CA mount = %+v", mounts[1])
			}
			var items []corev1.KeyToPath
			for _, name := range slices.Sorted(maps.Keys(bundles)) {
				items = append(items, corev1.KeyToPath{Key: digestName(string(bundles[name])), Path: name})
			}
			if volume.Secret == nil || volume.Secret.SecretName == key.Name || !slices.Equal(volume.Secret.Items, items) {
				t.Fatalf("unexpected CA projection = %+v", volume.Secret)
			}
			secret = corev1.Secret{}
			if err := c.Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: volume.Secret.SecretName}, &secret); err != nil {
				t.Fatal(err)
			}
			if secret.Immutable == nil || !*secret.Immutable || len(secret.Data) != len(bundles) || secret.UID == "" || d.Spec.Template.Annotations["cf-gateway.dev/ca-uid"] != string(secret.UID) {
				t.Fatalf("bad CA revision: %s UID %q", secret.Name, secret.UID)
			}
			for _, item := range items {
				if !bytes.Equal(secret.Data[item.Key], bundles[item.Path]) {
					t.Fatalf("wrong bytes for %s", item.Path)
				}
			}
			pod.Volumes = pod.Volumes[:1]
			pod.Containers[0].VolumeMounts = mounts[:1]
		}
		if !equality.Semantic.DeepEqual(*pod, base) {
			t.Fatal("CA reconciliation changed unrelated pod settings")
		}
		return &d
	}

	setStatus := func(d *appsv1.Deployment, replicas int32, terminating *int32) {
		t.Helper()
		d.Status = appsv1.DeploymentStatus{
			ObservedGeneration: d.Generation, Replicas: replicas, TerminatingReplicas: terminating,
			UpdatedReplicas: 2, AvailableReplicas: 2,
		}
		if err := c.Status().Update(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	first, second := newTestCA(t), newTestCA(t)
	one, two := digestName("team/one"), digestName("team/two")
	bundles := map[string][]byte{one: []byte(first), two: []byte(second)}
	d := reconcile(bundles, false)
	setStatus(d, 2, nil)
	reconcile(bundles, false)
	old := createConnectorPods(t, c, d, "old")
	d.Status.AvailableReplicas = 1
	if err := c.Status().Update(ctx, d); err != nil {
		t.Fatal(err)
	}
	reconcile(bundles, false)
	setStatus(d, 2, nil)
	if next := reconcile(bundles, true); next.ResourceVersion != d.ResourceVersion {
		t.Fatal("unchanged CA bundles triggered a Deployment update")
	}
	delete(bundles, one)
	bundles[two] = []byte(newTestCA(t))
	d = reconcile(bundles, false)
	setStatus(d, 2, nil)
	current := createConnectorPods(t, c, d, "new")
	reconcile(bundles, false)
	removeConnectorPods(t, c, old)
	setStatus(d, 3, nil)
	d = reconcile(bundles, false)
	setStatus(d, 2, new(int32(1)))
	d = reconcile(bundles, false)
	setStatus(d, 2, new(int32(0)))
	reconcile(bundles, true)
	d = reconcile(nil, false)
	removeConnectorPods(t, c, current)
	createConnectorPods(t, c, d, "plain")
	setStatus(d, 2, nil)
	reconcile(nil, true)
}

func digestName(s string) string { return fmt.Sprintf("%x.crt", sha256.Sum256([]byte(s))) }

func assignSecretUID(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
	if _, ok := obj.(*corev1.Secret); ok && obj.GetUID() == "" {
		obj.SetUID(uuid.NewUUID())
	}
	return c.Create(ctx, obj, opts...)
}

func createConnectorPods(t *testing.T, c client.Client, d *appsv1.Deployment, prefix string) []*corev1.Pod {
	t.Helper()
	var pods []*corev1.Pod
	for i := range *d.Spec.Replicas {
		tmpl := d.Spec.Template.DeepCopy()
		p := &corev1.Pod{ObjectMeta: tmpl.ObjectMeta, Spec: tmpl.Spec}
		p.Name, p.Namespace = fmt.Sprintf("%s-%d", prefix, i), d.Namespace
		if err := c.Create(t.Context(), p); err != nil {
			t.Fatal(err)
		}
		p.Status = corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
		if err := c.Status().Update(t.Context(), p); err != nil {
			t.Fatal(err)
		}
		pods = append(pods, p)
	}
	return pods
}

func removeConnectorPods(t *testing.T, c client.Client, pods []*corev1.Pod) {
	t.Helper()
	for _, p := range pods {
		if err := c.Delete(t.Context(), p, client.GracePeriodSeconds(0)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestConnectorCAConflicts(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	gw := &v1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "team", UID: "1234"}}
	ca := []byte("CA")
	key := fmt.Sprintf("%x.crt", sha256.Sum256(ca))
	for _, tc := range []struct {
		name, key, volume, mount string
	}{
		{name: "token key", key: "token"},
		{name: "traversal", key: "../" + key},
		{name: "volume", key: key, volume: "cf-gateway-ca"},
		{name: "mount", key: key, mount: "/etc/cf-gateway/ca/"},
		{name: "parent", key: key, mount: "/etc/cf-gateway"},
		{name: "root", key: key, mount: "/"},
		{name: "child", key: key, mount: "/etc/cf-gateway/ca/other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := fake.NewClientBuilder().Build()
			r := reconciler{Client: c, reader: c, config: config{namespace: "ctrl", replicas: 1}}
			if tc.volume != "" {
				r.config.pod.Volumes = []corev1.Volume{{Name: tc.volume}}
			}
			if tc.mount != "" {
				r.config.pod.Containers = []corev1.Container{{Name: "cloudflared", VolumeMounts: []corev1.VolumeMount{{Name: "other", MountPath: tc.mount}}}}
			}
			if _, err := r.syncTestConnector(ctx, gw, "private", map[string][]byte{tc.key: ca}); err == nil {
				t.Fatal("accepted conflicting CA bundle or mount")
			}
			if err := c.Get(ctx, client.ObjectKey{Namespace: "ctrl", Name: "cfg-1234"}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
				t.Fatalf("expected no Secret on conflict, got %v", err)
			}
		})
	}
}

func (r *reconciler) syncTestConnector(ctx context.Context, gw *v1.Gateway, token string, bundles map[string][]byte) (bool, error) {
	rollout, err := r.connectorCAs(ctx, gw, bundles)
	if err != nil {
		return false, err
	}
	return r.ensureConnector(ctx, gw, token, rollout)
}

func TestCARevisionLifetime(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fail := false
	rejected := errors.New("deployment unavailable")
	c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Create: assignSecretUID,
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, ok := obj.(*appsv1.Deployment); ok && fail && len(opts) == 0 {
				return rejected
			}
			return c.Update(ctx, obj, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if s, ok := obj.(*corev1.Secret); ok && s.Name != "cfg-1234" {
				guard := (&client.DeleteOptions{}).ApplyOptions(opts).Preconditions
				if guard == nil || guard.UID == nil || guard.ResourceVersion == nil || *guard.UID != s.UID || *guard.ResourceVersion != s.ResourceVersion {
					t.Fatal("unguarded revision deletion")
				}
			}
			return c.Delete(ctx, obj, opts...)
		},
	}).Build()
	gw := &v1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "team", UID: "1234"}}
	cfg := config{namespace: "ctrl", replicas: 1}
	key := client.ObjectKey{Namespace: "ctrl", Name: "cfg-1234"}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	apply := func(content byte, ready bool) *appsv1.Deployment {
		t.Helper()
		r := reconciler{Client: c, reader: c, config: cfg}
		b := bytes.Repeat([]byte{content}, 512*1024)
		got, err := r.syncTestConnector(ctx, gw, "private", map[string][]byte{digestName("team/a"): b, digestName("team/shared"): b})
		if fail && !errors.Is(err, rejected) || !fail && err != nil || got != ready {
			t.Fatalf("ready=%v want=%v, failed write=%v, err=%v", got, ready, fail, err)
		}
		var d appsv1.Deployment
		check(c.Get(ctx, key, &d))
		return &d
	}
	checkRevisions := func(want string) {
		t.Helper()
		var secrets corev1.SecretList
		check(c.List(ctx, &secrets, client.InNamespace("ctrl"), client.MatchingLabels{gatewayUID: "1234"}))
		var got []byte
		for _, s := range secrets.Items {
			if s.Name == key.Name || s.Annotations[gatewayKey] != "team/gw" {
				continue
			}
			if len(s.Data) != 1 || s.Immutable == nil || !*s.Immutable {
				t.Fatalf("unexpected data in %s", s.Name)
			}
			for k, b := range s.Data {
				if len(b) != 512*1024 || digestName(string(b)) != k {
					t.Fatalf("invalid revision %s", s.Name)
				}
				got = append(got, b[0])
			}
		}
		slices.Sort(got)
		if string(got) != want {
			t.Fatalf("revisions = %q, want %q", got, want)
		}
	}
	d := apply('a', false)
	old := createConnectorPods(t, c, d, "old")
	d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
	check(c.Status().Update(ctx, d))
	apply('a', true)
	var token corev1.Secret
	check(c.Get(ctx, key, &token))
	fail = true
	for _, content := range []byte("xyzbb") {
		if attempt := apply(content, false); attempt.ResourceVersion != d.ResourceVersion {
			t.Fatal("failed update changed deployment")
		}
		checkRevisions("a" + string(content))
	}
	fail = false
	b := apply('b', false)
	rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Namespace: "ctrl", Name: "active", Labels: b.Spec.Template.Labels}, Spec: appsv1.ReplicaSetSpec{Replicas: new(int32(1)), Template: b.Spec.Template}}
	check(c.Create(ctx, rs))
	apply('m', false)
	apply('n', false)
	checkRevisions("abmn")
	apply('b', false)
	d = apply('c', false)
	checkRevisions("abc")
	current := createConnectorPods(t, c, d, "current")
	old[0].Finalizers = []string{"example.org/slow"}
	check(c.Update(ctx, old[0]))
	removeConnectorPods(t, c, old)
	apply('c', false)
	checkRevisions("abc")
	check(c.Get(ctx, client.ObjectKeyFromObject(old[0]), old[0]))
	old[0].Finalizers = nil
	check(c.Update(ctx, old[0]))
	apply('c', false)
	checkRevisions("abc")
	rs.Spec.Replicas = new(int32(0))
	check(c.Update(ctx, rs))
	rs.Status.Replicas = 1
	check(c.Status().Update(ctx, rs))
	apply('c', false)
	checkRevisions("abc")
	rs.Status.Replicas = 0
	check(c.Status().Update(ctx, rs))
	foreign := &corev1.Secret{ObjectMeta: cfg.connectorMeta(gw)}
	foreign.Name += "-ca-foreign"
	foreign.Labels[caRevision] = "true"
	foreign.Annotations[gatewayKey] = "team/other"
	check(c.Create(ctx, foreign))
	r := reconciler{Client: c, reader: c, config: cfg}
	latest := bytes.Repeat([]byte{'c'}, 512*1024)
	observed, err := r.connectorCAs(ctx, gw, map[string][]byte{digestName("team/a"): latest, digestName("team/shared"): latest})
	check(err)
	if !observed.complete {
		t.Fatal("expected a completed rollout before concurrent change")
	}
	rs.Spec.Replicas = new(int32(1))
	check(c.Update(ctx, rs))
	if ready, err := r.ensureConnector(ctx, gw, "private", observed); err != nil || ready {
		t.Fatalf("late ReplicaSet: ready=%v error=%v", ready, err)
	}
	checkRevisions("abc")
	rs.Spec.Replicas = new(int32(0))
	check(c.Update(ctx, rs))
	late := createConnectorPods(t, c, b, "late")
	if ready, err := r.ensureConnector(ctx, gw, "private", observed); err != nil || ready {
		t.Fatalf("late Pod: ready=%v error=%v", ready, err)
	}
	checkRevisions("abc")
	removeConnectorPods(t, c, late)
	rollback := d.DeepCopy()
	rollback.Spec = b.Spec
	check(c.Update(ctx, rollback))
	if ready, err := r.ensureConnector(ctx, gw, "private", observed); err != nil || ready {
		t.Fatalf("stale Deployment snapshot: ready=%v error=%v", ready, err)
	}
	checkRevisions("abc")
	rollback.Spec = d.Spec
	check(c.Update(ctx, rollback))
	for _, phase := range []corev1.PodPhase{corev1.PodFailed, corev1.PodSucceeded} {
		p := createConnectorPods(t, c, b, strings.ToLower(string(phase)))[0]
		p.Status = corev1.PodStatus{Phase: phase}
		check(c.Status().Update(ctx, p))
	}
	apply('c', true)
	checkRevisions("c")
	var after corev1.Secret
	check(c.Get(ctx, key, &after))
	if token.ResourceVersion != after.ResourceVersion {
		t.Fatal("CA updates rewrote token")
	}
	stop := func(want bool) {
		t.Helper()
		done, err := r.stopConnector(ctx, gw)
		check(err)
		if done != want {
			t.Fatalf("stop=%v want %v", done, want)
		}
	}
	stop(false)
	checkRevisions("c")
	stop(false)
	checkRevisions("c")
	current[0].Finalizers = []string{"example.org/slow"}
	check(c.Update(ctx, current[0]))
	removeConnectorPods(t, c, current)
	stop(false)
	checkRevisions("c")
	check(c.Get(ctx, client.ObjectKeyFromObject(current[0]), current[0]))
	current[0].Status = corev1.PodStatus{Phase: corev1.PodFailed}
	check(c.Status().Update(ctx, current[0]))
	stop(true)
	checkRevisions("")
	check(c.Get(ctx, client.ObjectKeyFromObject(foreign), &after))
	if foreign.ResourceVersion != after.ResourceVersion {
		t.Fatal("foreign revision modified")
	}
}

func TestCAProjectionDrift(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{Create: assignSecretUID}).Build()
	r := reconciler{Client: c, reader: c, config: config{namespace: "ctrl", replicas: 1}}
	gw := &v1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "team", UID: "1234"}}
	file := digestName("team/trust")
	bundles := map[string][]byte{file: []byte(newTestCA(t))}
	if _, err := r.syncTestConnector(ctx, gw, "private", bundles); err != nil {
		t.Fatal(err)
	}
	var d appsv1.Deployment
	if err := c.Get(ctx, client.ObjectKey{Namespace: "ctrl", Name: "cfg-1234"}, &d); err != nil {
		t.Fatal(err)
	}
	d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
	if err := c.Status().Update(ctx, &d); err != nil {
		t.Fatal(err)
	}
	pods := createConnectorPods(t, c, &d, "live")
	if ready, err := r.syncTestConnector(ctx, gw, "private", bundles); err != nil || !ready {
		t.Fatalf("not ready: %v", err)
	}
	var revision corev1.Secret
	if err := c.Get(ctx, client.ObjectKey{Namespace: d.Namespace, Name: d.Spec.Template.Spec.Volumes[0].Secret.SecretName}, &revision); err != nil {
		t.Fatal(err)
	}
	r.Client = interceptor.NewClient(c, interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if update, ok := obj.(*appsv1.Deployment); ok {
				update.Spec = *d.Spec.DeepCopy()
			}
			return c.Update(ctx, obj, opts...)
		},
	})
	expanded := map[string][]byte{file: append(slices.Clone(bundles[file]), newTestCA(t)...)}
	for _, desired := range []map[string][]byte{expanded, nil} {
		if ready, err := r.syncTestConnector(ctx, gw, "private", desired); err != nil || ready {
			t.Errorf("admission kept old template: ready=%v, error=%v", ready, err)
		}
		if err := c.Get(ctx, client.ObjectKeyFromObject(&revision), &corev1.Secret{}); err != nil {
			t.Fatalf("removed mounted revision: %v", err)
		}
	}
	for name, mutate := range map[string]func(*corev1.PodSpec){
		"wrong container": func(p *corev1.PodSpec) { p.Containers[0].Name = "sidecar" },
		"writable":        func(p *corev1.PodSpec) { p.Containers[0].VolumeMounts[0].ReadOnly = false },
		"subPath":         func(p *corev1.PodSpec) { p.Containers[0].VolumeMounts[0].SubPath = "file" },
		"subPathExpr":     func(p *corev1.PodSpec) { p.Containers[0].VolumeMounts[0].SubPathExpr = "$(FILE)" },
		"overlap": func(p *corev1.PodSpec) {
			p.Containers[0].VolumeMounts = append(p.Containers[0].VolumeMounts, corev1.VolumeMount{Name: "other", MountPath: caDir + "/file"})
		},
		"wrong path":        func(p *corev1.PodSpec) { p.Volumes[0].Secret.Items[0].Path = digestName("other") },
		"wrong secret":      func(p *corev1.PodSpec) { p.Volumes[0].Secret.SecretName = "foreign" },
		"unreadable item":   func(p *corev1.PodSpec) { p.Volumes[0].Secret.Items[0].Mode = new(int32(0)) },
		"unreadable volume": func(p *corev1.PodSpec) { p.Volumes[0].Secret.DefaultMode = new(int32(0)) },
	} {
		t.Run(name, func(t *testing.T) {
			for _, target := range []string{"Deployment", "Pod"} {
				deployment, pod := d.DeepCopy(), pods[0].DeepCopy()
				if target == "Deployment" {
					mutate(&deployment.Spec.Template.Spec)
				} else {
					mutate(&pod.Spec)
				}
				reader := fake.NewClientBuilder().WithObjects(deployment, pod, revision.DeepCopy()).Build()
				probe := reconciler{reader: reader, config: r.config}
				observed, err := probe.connectorCAs(ctx, gw, bundles)
				if err != nil || observed.complete || len(observed.deployed) != 0 {
					t.Errorf("accepted drift on %s: %v", target, err)
				}
			}
		})
	}
}

func TestCARevisionDriftRequiresNewPods(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"bytes", "extra", "mutable", "recreated", "missing", "foreign"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			j := newGatewayJourney(t)
			j.createService("apps", "svc", "10.42.0.10")
			route := j.createHTTPRoute("svc", "/", "svc", "apps")
			j.requireNoError(j.r.Create(ctx, tlsPolicyFor("apps", "svc")))
			ca := newTestCA(t)
			j.requireNoError(j.r.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "svc"}, Data: map[string]string{"ca.crt": ca}}))
			sync := func() { j.reconcile(routeRequests(route), j.gatewayKey) }
			sync()
			j.readyConnector()
			j.checkCA("/", "https://10.42.0.10:8080", "svc", "service.internal", ca)
			d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "connectors", Name: "cfg-1234"}}
			j.get(d)
			s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: d.Namespace, Name: d.Spec.Template.Spec.Volumes[0].Secret.SecretName}}
			j.get(s)
			prior := s.UID
			switch kind {
			case "bytes":
				s.Data[digestName(ca)] = []byte(newTestCA(t))
				j.requireNoError(j.r.Update(ctx, s))
			case "extra":
				s.Data["unused"] = []byte("unexpected")
				j.requireNoError(j.r.Update(ctx, s))
			case "mutable":
				s.Immutable = new(false)
				j.requireNoError(j.r.Update(ctx, s))
			case "recreated", "missing":
				j.requireNoError(j.r.Delete(ctx, s))
				if kind == "recreated" {
					s.ResourceVersion = ""
					s.UID = ""
					j.requireNoError(j.r.Create(ctx, s))
				}
			case "foreign":
				s.Annotations[gatewayKey] = "someone/else"
				j.requireNoError(j.r.Update(ctx, s))
			}
			gw := &v1.Gateway{}
			j.requireNoError(j.r.Get(ctx, j.gatewayKey, gw))
			state, err := j.r.caState(ctx, gw)
			j.requireNoError(err)
			if len(state.preferred()) != 0 {
				t.Fatal("invalid revision received bundle priority")
			}
			for range 2 {
				sync()
				j.checkIngress("/", "http_status:503")
				j.checkGateway(1, metav1.ConditionFalse, "Pending")
			}
			j.get(d)
			if d.Spec.Template.Annotations[caUID] == string(prior) {
				t.Fatal("drift retained old UID")
			}
			j.readyConnector()
			j.checkCA("/", "https://10.42.0.10:8080", "svc", "service.internal", ca)
			if kind == "foreign" {
				rv := s.ResourceVersion
				j.get(s)
				if rv != s.ResourceVersion {
					t.Fatal("foreign Secret modified")
				}
			}
		})
	}
}
