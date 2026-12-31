package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	v1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/patrickdappollonio/cf-gateway/internal/cloudflare"
	"github.com/patrickdappollonio/cf-gateway/internal/gateway"
)

const (
	classHistory   = "cf-gateway.dev/gateway-class"
	accountHistory = "cf-gateway.dev/account-sha256"
	tunnelHistory  = "cf-gateway.dev/tunnel-id"
	zoneHistory    = "cf-gateway.dev/dns-zone-ids"
	finalizer      = "cf-gateway.dev/tunnel"
	resync         = 5 * time.Minute
)

type tunnelProvider interface {
	AccountID() string
	DNSZones([]cloudflare.Rule) (configured, required []string)
	Ensure(context.Context, string, string) (string, string, error)
	PublishIngress(context.Context, string, string, []cloudflare.Rule) (cloudflare.DNSPlan, error)
	Delete(context.Context, string, string, []string) ([]string, error)
}

type reconciler struct {
	client.Client
	reader   client.Reader
	events   events.EventRecorder
	provider tunnelProvider
	config   config
}

// Reconcile handles a Gateway or a cluster-scoped GatewayClass request.
func (r *reconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, reconcileErr error) {
	log := ctrl.LoggerFrom(ctx)
	if req.Namespace != "" {
		log = log.WithValues("gateway", req.String())
		ctx = ctrl.LoggerInto(ctx, log)
	}
	if log.V(4).Enabled() {
		start := time.Now()
		defer func() {
			log.V(4).Info("Reconcile finished", "duration", time.Since(start).String(), "failed", reconcileErr != nil, "requeueAfter", result.RequeueAfter.String())
		}()
	}
	var class v1.GatewayClass
	err := r.reader.Get(ctx, client.ObjectKey{Name: r.config.class}, &class)
	if err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, resourceError("read GatewayClass", err)
	}
	ours := class.Spec.ControllerName == gateway.ControllerName && class.DeletionTimestamp.IsZero()
	if req.Namespace == "" {
		if !ours || req.Name != r.config.class {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{RequeueAfter: resync}, resourceError("update GatewayClass status", r.classStatus(ctx, &class))
	}
	var gw v1.Gateway
	if err := r.reader.Get(ctx, req.NamespacedName, &gw); err != nil {
		if apierrors.IsNotFound(err) {
			gw.Namespace, gw.Name = req.Namespace, req.Name
			return ctrl.Result{}, resourceError("clear route and policy status", r.clearParents(ctx, &gw))
		}
		return ctrl.Result{}, resourceError("read Gateway", err)
	}
	current := string(gw.Spec.GatewayClassName) == r.config.class
	if controllerutil.ContainsFinalizer(&gw, finalizer) {
		owner := gw.Annotations[classHistory]
		if owner != r.config.class {
			if !current {
				return ctrl.Result{}, nil
			}
			if owner == "" {
				return ctrl.Result{}, errors.New("restore the original " + classHistory + " annotation")
			}
			return ctrl.Result{RequeueAfter: 3 * time.Second}, nil
		}
		if !current {
			return r.retire(ctx, &gw, false)
		}
	} else if !current {
		// Installations share a controller name in route and policy status.
		var target v1.GatewayClass
		err := r.reader.Get(ctx, client.ObjectKey{Name: string(gw.Spec.GatewayClassName)}, &target)
		if err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, resourceError("read target GatewayClass", err)
		}
		if target.Spec.ControllerName == gateway.ControllerName {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, resourceError("clear route and policy status", r.clearParents(ctx, &gw))
	}
	if !ours || !gw.DeletionTimestamp.IsZero() || class.Spec.ParametersRef != nil {
		return r.retire(ctx, &gw, ours)
	}
	snapshot, err := r.snapshot(ctx, &gw)
	if err != nil {
		return ctrl.Result{}, resourceError("read Gateway resources", err)
	}
	rollout, mountErr := r.caState(ctx, &gw)
	var guardErr error
	if gateway.PostQuantumEnabled(&gw, snapshot.DefaultPostQuantum) && hasStrictRoute(snapshot) {
		snapshot.PostQuantumPending = true
		if mountErr == nil {
			snapshot.PostQuantumPending, guardErr = r.postQuantumPending(ctx, &gw, rollout.current)
		}
	}
	compiled := r.prepareCAs(ctx, &snapshot)
	if snapshot.CAStore != nil {
		snapshot.PreferredCABundles = rollout.preferred()
		compiled = gateway.Compile(snapshot)
	}
	if !controllerutil.ContainsFinalizer(&gw, finalizer) && meta.IsStatusConditionTrue(compiled.GatewayConditions, "Accepted") {
		if err := r.recordHistory(ctx, &gw, nil, gw.Annotations[tunnelHistory]); err != nil {
			return ctrl.Result{}, err
		}
	}
	compiled, claimErr := r.claimPolicyAncestors(ctx, &snapshot, compiled)
	if err := r.checkGateway(ctx, &gw); err != nil {
		return ctrl.Result{}, errors.Join(claimErr, err)
	}
	log.V(4).Info("Compiled Gateway", "rules", len(compiled.Rules), "httpRoutes", len(snapshot.HTTPRoutes), "tcpRoutes", len(snapshot.TCPRoutes))
	state, syncErr := r.program(ctx, &gw, compiled, rollout, mountErr)
	if syncErr != nil {
		state.message = syncErr.Error()
		r.events.Eventf(&gw, nil, corev1.EventTypeWarning, "ProgrammingFailed", "Sync", "%s", state.message)
	}
	if state.id != "" {
		ctx = ctrl.LoggerInto(ctx, log.WithValues("tunnelID", state.id))
	}
	statusErr := r.gatewayStatus(ctx, &gw, compiled, state)
	routeErr := r.routeStatuses(ctx, snapshot, compiled)
	if err := errors.Join(
		syncErr, snapshot.CAStore.Err(), claimErr, resourceError("observe post-quantum connectors", guardErr),
		resourceError("update Gateway status", statusErr), resourceError("update route and policy status", routeErr),
	); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: resync}, nil
}

func (r *reconciler) routes(ctx context.Context, match client.MatchingFields) ([]v1.HTTPRoute, []v1.TCPRoute, error) {
	var http v1.HTTPRouteList
	var tcp v1.TCPRouteList
	if err := r.List(ctx, &http, match); err != nil {
		return nil, nil, err
	}
	if err := r.List(ctx, &tcp, match); err != nil {
		return nil, nil, err
	}
	return http.Items, tcp.Items, nil
}

func (r *reconciler) clearParents(ctx context.Context, gw *v1.Gateway) error {
	key := client.ObjectKeyFromObject(gw)
	http, tcp, err := r.routes(ctx, client.MatchingFields{parentIndex: key.String()})
	if err != nil {
		return err
	}

	var policies v1.BackendTLSPolicyList
	policyErr := r.List(ctx, &policies)
	snapshot := gateway.Snapshot{Gateway: gw, HTTPRoutes: http, TCPRoutes: tcp, BackendTLSPolicies: policies.Items}
	return errors.Join(policyErr, r.routeStatuses(ctx, snapshot, gateway.Result{}))
}

func (r *reconciler) snapshot(ctx context.Context, gw *v1.Gateway) (gateway.Snapshot, error) {
	http, tcp, err := r.routes(ctx, client.MatchingFields{parentIndex: client.ObjectKeyFromObject(gw).String()})
	if err != nil {
		return gateway.Snapshot{}, err
	}
	var services corev1.ServiceList
	var namespaces corev1.NamespaceList
	var grants v1.ReferenceGrantList
	var policies v1.BackendTLSPolicyList
	if err := r.reader.List(ctx, &policies); err != nil {
		return gateway.Snapshot{}, fmt.Errorf("failed to list BackendTLSPolicies: %w", err)
	}
	var serviceReader client.Reader = r.Client
	if hasNamedServiceTarget(policies.Items) {
		serviceReader = r.reader
	}
	if err := serviceReader.List(ctx, &services); err != nil {
		return gateway.Snapshot{}, fmt.Errorf("failed to list Services: %w", err)
	}
	for _, list := range []client.ObjectList{&namespaces, &grants} {
		if err := r.List(ctx, list); err != nil {
			return gateway.Snapshot{}, fmt.Errorf("failed to list %T: %w", list, err)
		}
	}
	return gateway.Snapshot{
		BackendTLSPolicies: policies.Items,
		Gateway:            gw, ClusterDomain: r.config.domain,
		DefaultPostQuantum: r.config.run.PostQuantum,
		HTTPRoutes:         http, TCPRoutes: tcp,
		Services: services.Items, Namespaces: namespaces.Items, ReferenceGrants: grants.Items,
	}, nil
}

type programming struct {
	id      string
	ready   bool
	message string
}

func (r *reconciler) accountHash() string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(r.provider.AccountID())))
}

func (r *reconciler) recordedZones(gw *v1.Gateway) ([]string, error) {
	if gw.Annotations[accountHistory] != r.accountHash() {
		return nil, errors.New("restore the original Cloudflare account and verify the " + accountHistory + " annotation")
	}
	if id, present := gw.Annotations[tunnelHistory]; present && id == "" {
		return nil, errors.New("restore the verified " + tunnelHistory + " annotation")
	}
	var ids []string
	if json.Unmarshal([]byte(gw.Annotations[zoneHistory]), &ids) != nil || ids == nil ||
		slices.ContainsFunc(ids, func(id string) bool { return !cloudflare.ValidZoneID(id) }) {
		return nil, errors.New("restore the missing or invalid " + zoneHistory + " annotation from verified DNS history")
	}
	slices.Sort(ids)
	return slices.Compact(ids), nil
}

func configuredZones(ids, configured []string) ([]string, error) {
	var zones []string
	for _, id := range ids {
		if _, ok := slices.BinarySearch(configured, id); ok {
			zones = append(zones, id)
		}
	}
	if len(zones) != len(ids) {
		return zones, errors.New("restore the zone mappings and token access for all IDs in " + zoneHistory)
	}
	return zones, nil
}

func (r *reconciler) recordHistory(ctx context.Context, gw *v1.Gateway, ids []string, tunnelID string) error {
	if ids == nil {
		ids = []string{}
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return errors.New("failed to encode DNS zone IDs")
	}
	recorded := func(g *v1.Gateway) bool {
		id, present := g.Annotations[tunnelHistory]
		return controllerutil.ContainsFinalizer(g, finalizer) && g.Annotations[classHistory] == r.config.class &&
			g.Annotations[accountHistory] == r.accountHash() && g.Annotations[zoneHistory] == string(raw) && id == tunnelID && present == (tunnelID != "")
	}
	if recorded(gw) {
		return nil
	}
	next := gw.DeepCopy()
	controllerutil.AddFinalizer(next, finalizer)
	if next.Annotations == nil {
		next.Annotations = make(map[string]string)
	}
	next.Annotations[classHistory] = r.config.class
	next.Annotations[accountHistory] = r.accountHash()
	next.Annotations[zoneHistory] = string(raw)
	if tunnelID != "" {
		next.Annotations[tunnelHistory] = tunnelID
	}
	if err := r.Patch(ctx, next, client.MergeFromWithOptions(gw, client.MergeFromWithOptimisticLock{})); err != nil {
		return resourceError("record Gateway class, account, tunnel ID, DNS zones and finalizer", err)
	}
	if !recorded(next) || next.Spec.GatewayClassName != gw.Spec.GatewayClassName {
		return errors.New("Gateway admission did not retain class, account, tunnel ID, DNS zone IDs and finalizer")
	}
	*gw = *next
	return nil
}

func providerError(fallback string, err error) error {
	if msg := cloudflare.SafeMessage(err); msg != "" {
		return errors.New(msg)
	}
	return errors.New(fallback)
}

type resourceFailure struct {
	message string
	cause   error
}

func (e resourceFailure) Error() string        { return e.message }
func (e resourceFailure) Is(target error) bool { return errors.Is(e.cause, target) }

func resourceError(operation string, err error) error {
	if err == nil {
		return nil
	}
	message := "failed to " + operation
	if problem, ok := err.(connectorError); ok {
		return resourceFailure{message + ": " + problem.Error(), err}
	}
	if reason := resourceReason(err); reason != "" {
		message += ": " + string(reason)
	}
	return resourceFailure{message, err}
}

func resourceReason(err error) metav1.StatusReason {
	switch reason := apierrors.ReasonForError(err); reason {
	case metav1.StatusReasonForbidden, metav1.StatusReasonUnauthorized, metav1.StatusReasonConflict,
		metav1.StatusReasonInvalid, metav1.StatusReasonNotFound, metav1.StatusReasonAlreadyExists,
		metav1.StatusReasonTimeout, metav1.StatusReasonTooManyRequests, metav1.StatusReasonServiceUnavailable:
		return reason
	}
	return ""
}

func (r *reconciler) program(ctx context.Context, gw *v1.Gateway, compiled gateway.Result, rollout caRollout, caErr error) (programming, error) {
	accepted := meta.IsStatusConditionTrue(compiled.GatewayConditions, "Accepted")
	var history []string
	if controllerutil.ContainsFinalizer(gw, finalizer) {
		var err error
		history, err = r.recordedZones(gw)
		if err != nil {
			return programming{}, err
		}
	} else if !accepted {
		return programming{}, nil
	}

	rules := make([]cloudflare.Rule, len(compiled.Rules))
	for i, rule := range compiled.Rules {
		rules[i] = cloudflare.Rule(rule)
	}
	configured, required := r.provider.DNSZones(rules)
	history = append(history, required...)
	slices.Sort(history)
	history = slices.Compact(history)
	if err := r.recordHistory(ctx, gw, history, gw.Annotations[tunnelHistory]); err != nil {
		return programming{}, err
	}

	uid := string(gw.UID)
	id, token, tokenErr := r.provider.Ensure(ctx, uid, gw.Annotations[tunnelHistory])
	if id == "" {
		return programming{}, providerError("failed to obtain Cloudflare tunnel", tokenErr)
	}
	if id != gw.Annotations[tunnelHistory] {
		if err := r.recordHistory(ctx, gw, history, id); err != nil {
			return programming{}, err
		}
		ctrl.LoggerFrom(ctx).Info("Associated tunnel", "tunnelID", id)
	}
	if caErr == nil {
		rollout, caErr = r.observeCAs(ctx, rollout, compiled.CABundles)
	}
	caErr = resourceError("read cloudflared CA mounts", caErr)
	waitingForCA := false
	for i, rule := range rules {
		if path, ok := rule.Origin["caPool"].(string); ok && !rollout.deployed[strings.TrimPrefix(path, caDir+"/")] {
			rules[i].Service = "http_status:503"
			rules[i].Origin = nil
			waitingForCA = true
		}
	}
	zones, zoneErr := configuredZones(history, configured)
	syncDNS, err := r.provider.PublishIngress(ctx, uid, id, rules)
	if err != nil {
		return programming{}, errors.Join(zoneErr, caErr, providerError("failed to synchronize Cloudflare ingress", err))
	}
	var ready bool
	var connectorErr error
	var reason string
	switch {
	case tokenErr != nil || strings.TrimSpace(token) == "":
		connectorErr = providerError("failed to obtain cloudflared connector token", tokenErr)
		reason = "tokenUnavailable"
	case !accepted:
		reason = "gatewayNotAccepted"
	case caErr != nil:
		reason = "caError"
	default:
		ready, err = r.ensureConnector(ctx, gw, token, rollout)
		connectorErr = resourceError("reconcile cloudflared connector resources", err)
		if connectorErr != nil {
			reason = "connectorError"
		}
	}
	publishDNS := ready && !waitingForCA
	if !publishDNS && len(required) > 0 {
		log := ctrl.LoggerFrom(ctx).V(4)
		if reason == "" {
			log = log.WithValues("connectorReady", ready)
			reason = "connectorPending"
			if waitingForCA {
				reason = "caPending"
			}
		}
		log.Info("Deferring new DNS publication", "tunnelID", id, "reason", reason, "waitingForCA", waitingForCA)
	}
	retired, dnsErr := syncDNS(ctx, zones, publishDNS)
	if dnsErr != nil {
		dnsErr = providerError("failed to synchronize Cloudflare DNS", dnsErr)
	}
	historyErr := r.retireZones(ctx, gw, history, retired)
	if err := errors.Join(zoneErr, caErr, connectorErr, dnsErr, historyErr); err != nil || !accepted {
		return programming{}, err
	}
	if waitingForCA || !ready && len(compiled.CABundles) > 0 {
		return programming{id: id, message: "Waiting for cloudflared CA rollout"}, nil
	}
	return programming{id: id, ready: ready, message: "Waiting for cloudflared readiness"}, nil
}

func (r *reconciler) retireZones(ctx context.Context, gw *v1.Gateway, history, retired []string) error {
	if len(retired) == 0 {
		return nil
	}
	remaining := slices.DeleteFunc(history, func(id string) bool { return slices.Contains(retired, id) })
	return r.recordHistory(ctx, gw, remaining, gw.Annotations[tunnelHistory])
}

func (r *reconciler) cleanup(ctx context.Context, gw *v1.Gateway) (bool, error) {
	stopped, err := r.stopConnector(ctx, gw)
	if err != nil || !stopped {
		return false, resourceError("stop cloudflared connector resources", err)
	}
	ids, err := r.recordedZones(gw)
	if err != nil {
		return false, err
	}
	configured, _ := r.provider.DNSZones(nil)
	if _, err := configuredZones(ids, configured); err != nil {
		return false, err
	}
	retired, err := r.provider.Delete(ctx, string(gw.UID), gw.Annotations[tunnelHistory], ids)
	if err != nil {
		return false, errors.Join(providerError("failed to remove Cloudflare tunnel and DNS records", err), r.retireZones(ctx, gw, ids, retired))
	}
	return true, nil
}

func (r *reconciler) retire(ctx context.Context, gw *v1.Gateway, ours bool) (ctrl.Result, error) {
	managed := controllerutil.ContainsFinalizer(gw, finalizer)
	if !managed && (!ours || !gw.DeletionTimestamp.IsZero()) {
		return ctrl.Result{}, nil
	}
	statusErr := r.clearParents(ctx, gw)
	if gw.DeletionTimestamp.IsZero() && string(gw.Spec.GatewayClassName) == r.config.class {
		statusErr = errors.Join(statusErr, r.rejectGateway(ctx, gw))
	}
	statusErr = resourceError("update Gateway, route and policy status", statusErr)
	if !managed {
		return ctrl.Result{}, statusErr
	}
	if err := r.checkGateway(ctx, gw); err != nil {
		return ctrl.Result{}, errors.Join(statusErr, err)
	}
	done, err := r.cleanup(ctx, gw)
	if err != nil {
		r.events.Eventf(gw, nil, corev1.EventTypeWarning, "CleanupFailed", "Delete", "%s", err.Error())
		return ctrl.Result{}, errors.Join(statusErr, err)
	}
	if !done {
		if statusErr != nil {
			return ctrl.Result{}, statusErr
		}
		return ctrl.Result{RequeueAfter: 3 * time.Second}, nil
	}
	if statusErr != nil && gw.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, statusErr
	}
	before := gw.DeepCopy()
	controllerutil.RemoveFinalizer(gw, finalizer)
	delete(gw.Annotations, classHistory)
	delete(gw.Annotations, accountHistory)
	delete(gw.Annotations, zoneHistory)
	delete(gw.Annotations, tunnelHistory)
	err = r.Patch(ctx, gw, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	return ctrl.Result{}, errors.Join(statusErr, resourceError("release Gateway finalizer", client.IgnoreNotFound(err)))
}

func (r *reconciler) classStatus(ctx context.Context, class *v1.GatewayClass) error {
	c := metav1.Condition{Type: "Accepted", Status: metav1.ConditionTrue, Reason: "Accepted", Message: "GatewayClass is accepted", ObservedGeneration: class.Generation}
	if class.Spec.ParametersRef != nil {
		c.Status, c.Reason, c.Message = metav1.ConditionFalse, "InvalidParameters", "GatewayClass parameters are unsupported"
	}
	if !mergeCondition(&class.Status.Conditions, c) {
		return nil
	}
	return r.Status().Update(ctx, class)
}
