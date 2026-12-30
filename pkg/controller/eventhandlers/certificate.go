// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package eventhandlers

import (
	"context"
	"fmt"
	"slices"
	"strings"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	elbproxyv1alpha1 "github.com/aws/elb-envoy-remote-infra-provider/pkg/api/v1alpha1"
	"github.com/aws/elb-envoy-remote-infra-provider/pkg/logging"
)

// IndexKeyCertificateRef is the field-indexer key under which Gateways and ListenerSets are indexed
// by the "namespace/name" of every ELBProxyCertificate their listeners reference, so the
// certificate reconciler lists only the consumers of one certificate.
const IndexKeyCertificateRef = "spec.listeners.tls.certificateRefs.elbProxyCertificate"

// RegisterCertificateIndexers registers the IndexKeyCertificateRef field indexer on Gateways and
// ListenerSets. Must be called during controller setup, before the cache starts.
func RegisterCertificateIndexers(ctx context.Context, fieldIndexer client.FieldIndexer) error {
	for _, obj := range []client.Object{&gwapiv1.Gateway{}, &gwapiv1.ListenerSet{}} {
		if err := fieldIndexer.IndexField(ctx, obj, IndexKeyCertificateRef, IndexFuncCertificateRefs); err != nil {
			return fmt.Errorf("failed to index %T by ELBProxyCertificate reference: %w", obj, err)
		}
	}
	return nil
}

// IndexFuncCertificateRefs returns the IndexKeyCertificateRef values of a Gateway or ListenerSet.
func IndexFuncCertificateRefs(obj client.Object) []string {
	switch o := obj.(type) {
	case *gwapiv1.Gateway:
		return GatewayCertificates(o)
	case *gwapiv1.ListenerSet:
		return ListenerSetCertificates(o)
	}
	return nil
}

// GatewayCertificates returns the "namespace/name" of each ELBProxyCertificate the Gateway's
// terminating TLS listeners reference, without duplicates.
func GatewayCertificates(gw *gwapiv1.Gateway) []string {
	return referencedCertificates(gw.Namespace, gw.Spec.Listeners, func(l gwapiv1.Listener) *gwapiv1.ListenerTLSConfig { return l.TLS })
}

// ListenerSetCertificates returns the "namespace/name" of each ELBProxyCertificate the ListenerSet's
// terminating TLS listeners reference, without duplicates.
func ListenerSetCertificates(ls *gwapiv1.ListenerSet) []string {
	return referencedCertificates(ls.Namespace, ls.Spec.Listeners, func(l gwapiv1.ListenerEntry) *gwapiv1.ListenerTLSConfig { return l.TLS })
}

func referencedCertificates[L any](namespace string, listeners []L, tls func(L) *gwapiv1.ListenerTLSConfig) []string {
	var keys []string
	for _, l := range listeners {
		cfg := tls(l)
		// Only a terminating listener serves a certificate; Envoy Gateway resolves certificateRefs
		// for no other mode. An unset mode defaults to Terminate.
		if cfg == nil || (cfg.Mode != nil && *cfg.Mode != gwapiv1.TLSModeTerminate) {
			continue
		}
		for _, ref := range cfg.CertificateRefs {
			if !isELBProxyCertificateRef(ref) {
				continue
			}
			ns := namespace
			if ref.Namespace != nil && *ref.Namespace != "" {
				ns = string(*ref.Namespace)
			}
			key := ns + "/" + string(ref.Name)
			if !slices.Contains(keys, key) {
				keys = append(keys, key)
			}
		}
	}
	return keys
}

func isELBProxyCertificateRef(ref gwapiv1.SecretObjectReference) bool {
	return ref.Group != nil && string(*ref.Group) == elbproxyv1alpha1.GroupVersion.Group &&
		ref.Kind != nil && string(*ref.Kind) == elbproxyv1alpha1.ELBProxyCertificateKind
}

func enqueueCertificates(q workqueue.TypedRateLimitingInterface[reconcile.Request], keys ...[]string) {
	var seen []string
	for _, list := range keys {
		for _, key := range list {
			if slices.Contains(seen, key) {
				continue
			}
			seen = append(seen, key)
			ns, name, _ := strings.Cut(key, "/")
			q.Add(reconcile.Request{NamespacedName: client.ObjectKey{Namespace: ns, Name: name}})
		}
	}
}

// EnqueueCertificatesForGatewayEvent enqueues the ELBProxyCertificates a Gateway's listeners
// reference, so a listener that starts or stops using a certificate changes its consumers.
//
// Update filter: enqueues the certificates referenced before or after the change, and skips the
// enqueue when the references are unchanged.
type EnqueueCertificatesForGatewayEvent struct {
	log logging.Logger
}

var _ handler.TypedEventHandler[*gwapiv1.Gateway, reconcile.Request] = &EnqueueCertificatesForGatewayEvent{}

// NewEnqueueCertificatesForGatewayEvent returns a new handler for Gateway events.
func NewEnqueueCertificatesForGatewayEvent(log logging.Logger) *EnqueueCertificatesForGatewayEvent {
	return &EnqueueCertificatesForGatewayEvent{log: log}
}

// Create enqueues the certificates the new Gateway references.
func (h *EnqueueCertificatesForGatewayEvent) Create(
	_ context.Context,
	e event.TypedCreateEvent[*gwapiv1.Gateway],
	q workqueue.TypedRateLimitingInterface[reconcile.Request],
) {
	enqueueCertificates(q, GatewayCertificates(e.Object))
}

// Update enqueues the certificates referenced before or after the change, when they differ.
func (h *EnqueueCertificatesForGatewayEvent) Update(
	_ context.Context,
	e event.TypedUpdateEvent[*gwapiv1.Gateway],
	q workqueue.TypedRateLimitingInterface[reconcile.Request],
) {
	before, after := GatewayCertificates(e.ObjectOld), GatewayCertificates(e.ObjectNew)
	if slices.Equal(before, after) {
		return
	}
	h.log.V(1).Info("enqueuing certificates for gateway change", "gateway", e.ObjectNew.Namespace+"/"+e.ObjectNew.Name)
	enqueueCertificates(q, before, after)
}

// Delete enqueues the certificates the deleted Gateway referenced.
func (h *EnqueueCertificatesForGatewayEvent) Delete(
	_ context.Context,
	e event.TypedDeleteEvent[*gwapiv1.Gateway],
	q workqueue.TypedRateLimitingInterface[reconcile.Request],
) {
	enqueueCertificates(q, GatewayCertificates(e.Object))
}

// Generic is a no-op.
func (h *EnqueueCertificatesForGatewayEvent) Generic(
	_ context.Context,
	_ event.TypedGenericEvent[*gwapiv1.Gateway],
	_ workqueue.TypedRateLimitingInterface[reconcile.Request],
) {
}

// EnqueueCertificatesForListenerSetEvent enqueues the ELBProxyCertificates a ListenerSet's
// listeners reference, so a listener that starts or stops using a certificate changes its
// consumers. A change of parent Gateway also changes the consumers.
//
// Update filter: enqueues the certificates referenced before or after the change, and skips the
// enqueue when the references and the parent Gateway are unchanged.
type EnqueueCertificatesForListenerSetEvent struct {
	log logging.Logger
}

var _ handler.TypedEventHandler[*gwapiv1.ListenerSet, reconcile.Request] = &EnqueueCertificatesForListenerSetEvent{}

// NewEnqueueCertificatesForListenerSetEvent returns a new handler for ListenerSet events.
func NewEnqueueCertificatesForListenerSetEvent(log logging.Logger) *EnqueueCertificatesForListenerSetEvent {
	return &EnqueueCertificatesForListenerSetEvent{log: log}
}

// Create enqueues the certificates the new ListenerSet references.
func (h *EnqueueCertificatesForListenerSetEvent) Create(
	_ context.Context,
	e event.TypedCreateEvent[*gwapiv1.ListenerSet],
	q workqueue.TypedRateLimitingInterface[reconcile.Request],
) {
	enqueueCertificates(q, ListenerSetCertificates(e.Object))
}

// Update enqueues the certificates referenced before or after the change, when the references or
// the parent Gateway changed.
func (h *EnqueueCertificatesForListenerSetEvent) Update(
	_ context.Context,
	e event.TypedUpdateEvent[*gwapiv1.ListenerSet],
	q workqueue.TypedRateLimitingInterface[reconcile.Request],
) {
	before, after := ListenerSetCertificates(e.ObjectOld), ListenerSetCertificates(e.ObjectNew)
	if slices.Equal(before, after) && ListenerSetGatewayKey(e.ObjectOld) == ListenerSetGatewayKey(e.ObjectNew) {
		return
	}
	h.log.V(1).Info("enqueuing certificates for listenerset change", "listenerset", e.ObjectNew.Namespace+"/"+e.ObjectNew.Name)
	enqueueCertificates(q, before, after)
}

// Delete enqueues the certificates the deleted ListenerSet referenced.
func (h *EnqueueCertificatesForListenerSetEvent) Delete(
	_ context.Context,
	e event.TypedDeleteEvent[*gwapiv1.ListenerSet],
	q workqueue.TypedRateLimitingInterface[reconcile.Request],
) {
	enqueueCertificates(q, ListenerSetCertificates(e.Object))
}

// Generic is a no-op.
func (h *EnqueueCertificatesForListenerSetEvent) Generic(
	_ context.Context,
	_ event.TypedGenericEvent[*gwapiv1.ListenerSet],
	_ workqueue.TypedRateLimitingInterface[reconcile.Request],
) {
}

// EnqueueCertificatesForReferenceGrantEvent enqueues the ELBProxyCertificates a ReferenceGrant can
// grant access to, because a grant decides whether listeners in other namespaces are consumers.
// A grant that names a certificate enqueues it; a grant without a name enqueues every
// ELBProxyCertificate in its namespace.
//
// Update filter: enqueues the certificates granted before or after the change, and skips the
// enqueue when the spec is unchanged.
type EnqueueCertificatesForReferenceGrantEvent struct {
	log    logging.Logger
	client client.Reader
}

var _ handler.TypedEventHandler[*gwapiv1.ReferenceGrant, reconcile.Request] = &EnqueueCertificatesForReferenceGrantEvent{}

// NewEnqueueCertificatesForReferenceGrantEvent returns a new handler for ReferenceGrant events.
func NewEnqueueCertificatesForReferenceGrantEvent(log logging.Logger, c client.Reader) *EnqueueCertificatesForReferenceGrantEvent {
	return &EnqueueCertificatesForReferenceGrantEvent{log: log, client: c}
}

// Create enqueues the certificates the new grant covers.
func (h *EnqueueCertificatesForReferenceGrantEvent) Create(
	ctx context.Context,
	e event.TypedCreateEvent[*gwapiv1.ReferenceGrant],
	q workqueue.TypedRateLimitingInterface[reconcile.Request],
) {
	enqueueCertificates(q, h.granted(ctx, e.Object))
}

// Update enqueues the certificates covered before or after the change, when the spec changed.
func (h *EnqueueCertificatesForReferenceGrantEvent) Update(
	ctx context.Context,
	e event.TypedUpdateEvent[*gwapiv1.ReferenceGrant],
	q workqueue.TypedRateLimitingInterface[reconcile.Request],
) {
	if apiequality.Semantic.DeepEqual(e.ObjectOld.Spec, e.ObjectNew.Spec) {
		return
	}
	enqueueCertificates(q, h.granted(ctx, e.ObjectOld), h.granted(ctx, e.ObjectNew))
}

// Delete enqueues the certificates the deleted grant covered.
func (h *EnqueueCertificatesForReferenceGrantEvent) Delete(
	ctx context.Context,
	e event.TypedDeleteEvent[*gwapiv1.ReferenceGrant],
	q workqueue.TypedRateLimitingInterface[reconcile.Request],
) {
	enqueueCertificates(q, h.granted(ctx, e.Object))
}

// Generic is a no-op.
func (h *EnqueueCertificatesForReferenceGrantEvent) Generic(
	_ context.Context,
	_ event.TypedGenericEvent[*gwapiv1.ReferenceGrant],
	_ workqueue.TypedRateLimitingInterface[reconcile.Request],
) {
}

// granted returns the "namespace/name" of each ELBProxyCertificate the grant covers.
func (h *EnqueueCertificatesForReferenceGrantEvent) granted(ctx context.Context, grant *gwapiv1.ReferenceGrant) []string {
	var keys []string
	for _, to := range grant.Spec.To {
		if string(to.Group) != elbproxyv1alpha1.GroupVersion.Group || string(to.Kind) != elbproxyv1alpha1.ELBProxyCertificateKind {
			continue
		}
		if to.Name == nil || *to.Name == "" {
			return h.namespaceCertificates(ctx, grant.Namespace)
		}
		key := grant.Namespace + "/" + string(*to.Name)
		if !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	return keys
}

func (h *EnqueueCertificatesForReferenceGrantEvent) namespaceCertificates(ctx context.Context, namespace string) []string {
	list := &elbproxyv1alpha1.ELBProxyCertificateList{}
	if err := h.client.List(ctx, list, client.InNamespace(namespace)); err != nil {
		h.log.Error(err, "failed to list ELBProxyCertificates", "namespace", namespace)
		return nil
	}
	keys := make([]string, 0, len(list.Items))
	for i := range list.Items {
		keys = append(keys, namespace+"/"+list.Items[i].Name)
	}
	return keys
}

// EnqueueCertificatesForELBProxyConfigurationEvent enqueues every ELBProxyCertificate when an
// ELBProxyConfiguration changes, because a Gateway's proxy ARN appears in its status once the proxy
// exists.
//
// Update filter: skips the enqueue when neither the spec (generation) nor status.proxies changed.
type EnqueueCertificatesForELBProxyConfigurationEvent struct {
	log    logging.Logger
	client client.Reader
}

var _ handler.TypedEventHandler[*elbproxyv1alpha1.ELBProxyConfiguration, reconcile.Request] = &EnqueueCertificatesForELBProxyConfigurationEvent{}

// NewEnqueueCertificatesForELBProxyConfigurationEvent returns a new handler for
// ELBProxyConfiguration events.
func NewEnqueueCertificatesForELBProxyConfigurationEvent(log logging.Logger, c client.Reader) *EnqueueCertificatesForELBProxyConfigurationEvent {
	return &EnqueueCertificatesForELBProxyConfigurationEvent{log: log, client: c}
}

// Create enqueues every certificate.
func (h *EnqueueCertificatesForELBProxyConfigurationEvent) Create(
	ctx context.Context,
	_ event.TypedCreateEvent[*elbproxyv1alpha1.ELBProxyConfiguration],
	q workqueue.TypedRateLimitingInterface[reconcile.Request],
) {
	enqueueCertificates(q, h.all(ctx))
}

// Update enqueues every certificate when the spec or status.proxies changed.
func (h *EnqueueCertificatesForELBProxyConfigurationEvent) Update(
	ctx context.Context,
	e event.TypedUpdateEvent[*elbproxyv1alpha1.ELBProxyConfiguration],
	q workqueue.TypedRateLimitingInterface[reconcile.Request],
) {
	if e.ObjectOld.Generation == e.ObjectNew.Generation &&
		apiequality.Semantic.DeepEqual(e.ObjectOld.Status.Proxies, e.ObjectNew.Status.Proxies) {
		return
	}
	enqueueCertificates(q, h.all(ctx))
}

// Delete enqueues every certificate.
func (h *EnqueueCertificatesForELBProxyConfigurationEvent) Delete(
	ctx context.Context,
	_ event.TypedDeleteEvent[*elbproxyv1alpha1.ELBProxyConfiguration],
	q workqueue.TypedRateLimitingInterface[reconcile.Request],
) {
	enqueueCertificates(q, h.all(ctx))
}

// Generic is a no-op.
func (h *EnqueueCertificatesForELBProxyConfigurationEvent) Generic(
	_ context.Context,
	_ event.TypedGenericEvent[*elbproxyv1alpha1.ELBProxyConfiguration],
	_ workqueue.TypedRateLimitingInterface[reconcile.Request],
) {
}

func (h *EnqueueCertificatesForELBProxyConfigurationEvent) all(ctx context.Context) []string {
	list := &elbproxyv1alpha1.ELBProxyCertificateList{}
	if err := h.client.List(ctx, list); err != nil {
		h.log.Error(err, "failed to list ELBProxyCertificates")
		return nil
	}
	keys := make([]string, 0, len(list.Items))
	for i := range list.Items {
		keys = append(keys, list.Items[i].Namespace+"/"+list.Items[i].Name)
	}
	return keys
}
