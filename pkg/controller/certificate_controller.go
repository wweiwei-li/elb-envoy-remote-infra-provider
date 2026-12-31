// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	elbproxyv1alpha1 "github.com/aws/elb-envoy-remote-infra-provider/pkg/api/v1alpha1"
	elbproxyaws "github.com/aws/elb-envoy-remote-infra-provider/pkg/aws"
	"github.com/aws/elb-envoy-remote-infra-provider/pkg/controller/eventhandlers"
	"github.com/aws/elb-envoy-remote-infra-provider/pkg/deploy/elbproxy"
	"github.com/aws/elb-envoy-remote-infra-provider/pkg/infrastore"
	"github.com/aws/elb-envoy-remote-infra-provider/pkg/logging"
	elbproxyutil "github.com/aws/elb-envoy-remote-infra-provider/pkg/util"
)

const (
	certificateController = "elbproxy-certificate-controller"

	// ELBProxyCertificateFinalizer keeps an ELBProxyCertificate until its certificates are
	// disassociated from every proxy.
	ELBProxyCertificateFinalizer = "gateway.elbproxy.aws/certificate-finalizer"

	// certificateRequeue is how often a certificate with an association in progress is checked.
	// Associations settle asynchronously and nothing else wakes the reconciler.
	certificateRequeue = 10 * time.Second

	// maxCertificateProxies matches the MaxItems on ELBProxyCertificateStatus.Proxies.
	maxCertificateProxies = 32
)

// CertificateReconciler associates each ELBProxyCertificate with the proxy of every Gateway whose
// listeners reference it, and records in status.proxies what each proxy can serve.
//
// Envoy Gateway watches the resource, so a status write makes it translate again and call the
// Secret hook, which answers from the status it sends.
type CertificateReconciler struct {
	client       client.Client
	log          logging.Logger
	certificates elbproxy.CertificateManager
	cache        *infrastore.Cache
	recorder     record.EventRecorder
	requeueAfter time.Duration
}

// NewCertificateReconciler returns a CertificateReconciler.
func NewCertificateReconciler(
	c client.Client,
	elbProxy elbproxyaws.ELBProxyClient,
	cache *infrastore.Cache,
	log logging.Logger,
) *CertificateReconciler {
	return &CertificateReconciler{
		client:       c,
		log:          log.WithName(certificateController),
		certificates: elbproxy.NewDefaultCertificateManager(elbProxy, log.WithName(certificateController)),
		cache:        cache,
		requeueAfter: certificateRequeue,
	}
}

// SetupWithManager creates the certificate controller, registers its field indexers, and sets up
// its watches.
func (r *CertificateReconciler) SetupWithManager(ctx context.Context, mgr manager.Manager) error {
	r.recorder = mgr.GetEventRecorderFor(certificateController)
	if err := r.setupIndexes(ctx, mgr.GetFieldIndexer()); err != nil {
		return err
	}
	ctrl, err := controller.New(certificateController, mgr, controller.Options{
		Reconciler:              r,
		MaxConcurrentReconciles: maxConcurrentReconciles,
	})
	if err != nil {
		return err
	}
	return r.setupWatches(ctrl, mgr)
}

// setupIndexes registers the field indexers the reconciler lists consumers with.
// Must run before the informer cache starts.
func (r *CertificateReconciler) setupIndexes(ctx context.Context, fieldIndexer client.FieldIndexer) error {
	return eventhandlers.RegisterCertificateIndexers(ctx, fieldIndexer)
}

// setupWatches registers the watch sources that enqueue certificates.
func (r *CertificateReconciler) setupWatches(ctrl controller.Controller, mgr manager.Manager) error {
	if err := ctrl.Watch(source.Kind(mgr.GetCache(), &elbproxyv1alpha1.ELBProxyCertificate{},
		&handler.TypedEnqueueRequestForObject[*elbproxyv1alpha1.ELBProxyCertificate]{},
	)); err != nil {
		return err
	}
	if err := ctrl.Watch(source.Kind(mgr.GetCache(), &gwapiv1.Gateway{},
		eventhandlers.NewEnqueueCertificatesForGatewayEvent(r.log),
	)); err != nil {
		return err
	}
	if err := ctrl.Watch(source.Kind(mgr.GetCache(), &gwapiv1.ListenerSet{},
		eventhandlers.NewEnqueueCertificatesForListenerSetEvent(r.log),
	)); err != nil {
		return err
	}
	if err := ctrl.Watch(source.Kind(mgr.GetCache(), &gwapiv1.ReferenceGrant{},
		eventhandlers.NewEnqueueCertificatesForReferenceGrantEvent(r.log, mgr.GetClient()),
	)); err != nil {
		return err
	}
	return ctrl.Watch(source.Kind(mgr.GetCache(), &elbproxyv1alpha1.ELBProxyConfiguration{},
		eventhandlers.NewEnqueueCertificatesForELBProxyConfigurationEvent(r.log, mgr.GetClient()),
	))
}

// Reconcile associates the certificate with its consumers' proxies and reports the result.
func (r *CertificateReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	cert := &elbproxyv1alpha1.ELBProxyCertificate{}
	if err := r.client.Get(ctx, req.NamespacedName, cert); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	if !cert.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, cert)
	}
	if controllerutil.AddFinalizer(cert, ELBProxyCertificateFinalizer) {
		if err := r.client.Update(ctx, cert); err != nil {
			return reconcile.Result{}, err
		}
	}
	return r.reconcileUpdate(ctx, cert)
}

func (r *CertificateReconciler) reconcileUpdate(ctx context.Context, cert *elbproxyv1alpha1.ELBProxyCertificate) (reconcile.Result, error) {
	arn := cert.Spec.CertificateArn

	proxyKeys, err := r.consumingProxies(ctx, cert)
	if err != nil {
		return reconcile.Result{}, err
	}

	previous := make(map[string]elbproxyv1alpha1.CertificateProxyStatus, len(cert.Status.Proxies))
	for _, p := range cert.Status.Proxies {
		previous[elbproxyutil.ProxyKeyFromGatewayRef(p.GatewayRef)] = p
	}

	// Previous certificates still associated somewhere. A spec change adds the certificate the
	// proxies were serving, which stays in place until the new one is active everywhere.
	draining := make(map[string]struct{})
	for _, old := range cert.Status.DrainingCertificateArns {
		if old != arn {
			draining[old] = struct{}{}
		}
	}

	var proxies []elbproxyv1alpha1.CertificateProxyStatus
	allActive := true
	requeue := false
	for _, proxyKey := range proxyKeys {
		entry := elbproxyv1alpha1.CertificateProxyStatus{GatewayRef: elbproxyutil.GatewayRefFromProxyKey(proxyKey)}
		prev := previous[proxyKey]
		if prev.ServingCertificateArn != "" && prev.ServingCertificateArn != arn {
			draining[prev.ServingCertificateArn] = struct{}{}
		}

		proxyArn, ok := r.cache.ProxyArn(proxyKey)
		if !ok && prev.ProxyArn != "" {
			// The proxy was known, so the cache is still filling, for example after a restart. Keep
			// the entry as it was, so its listeners keep serving, and check again.
			proxies = append(proxies, prev)
			allActive, requeue = false, true
			continue
		}
		if !ok {
			// No proxy yet: nothing to associate, and the listener stays closed.
			setCertificateCondition(&entry.Conditions, metav1.ConditionFalse, elbproxyv1alpha1.CertificateReasonProxyNotReady,
				"The proxy for this Gateway does not exist yet", cert.Generation)
			proxies = append(proxies, entry)
			allActive, requeue = false, true
			continue
		}
		entry.ProxyArn = proxyArn

		association, err := r.certificates.Associate(ctx, proxyArn, arn)
		if err != nil {
			return reconcile.Result{}, err
		}

		switch code := associationCode(association); code {
		case elbproxyaws.CertificateAssociationStatusActive:
			entry.ServingCertificateArn = arn
			setCertificateCondition(&entry.Conditions, metav1.ConditionTrue, elbproxyv1alpha1.CertificateReasonAssociated,
				"The certificate is active on the proxy", cert.Generation)
			if readyChanged(prev, elbproxyv1alpha1.CertificateReasonAssociated, cert.Generation) {
				r.recorder.Eventf(cert, corev1.EventTypeNormal, CertificateEventReasonAssociated,
					"Certificate %s is active on the proxy for %s", arn, proxyKey)
			}
		case elbproxyaws.CertificateAssociationStatusAssociateFailed:
			// Keep serving the previous certificate, if any, rather than leave the listener closed.
			entry.ServingCertificateArn = previousServing(prev, arn)
			message := associationMessage(association, "The certificate association failed")
			setCertificateCondition(&entry.Conditions, metav1.ConditionFalse, elbproxyv1alpha1.CertificateReasonAssociationFailed,
				message, cert.Generation)
			if readyChanged(prev, elbproxyv1alpha1.CertificateReasonAssociationFailed, cert.Generation) {
				r.recorder.Eventf(cert, corev1.EventTypeWarning, CertificateEventReasonAssociationFailed,
					"Certificate %s failed to associate with the proxy for %s: %s", arn, proxyKey, message)
			}
			allActive = false
		default:
			entry.ServingCertificateArn = previousServing(prev, arn)
			setCertificateCondition(&entry.Conditions, metav1.ConditionFalse, elbproxyv1alpha1.CertificateReasonAssociationInProgress,
				associationMessage(association, fmt.Sprintf("The certificate association is %s", code)), cert.Generation)
			allActive, requeue = false, true
		}
		proxies = append(proxies, entry)
	}

	// Proxies that no longer serve a consumer: disassociate everything this resource put there.
	for proxyKey, prev := range previous {
		if slices.Contains(proxyKeys, proxyKey) {
			continue
		}
		if err := r.disassociateAll(ctx, cert, prev.ProxyArn, arn, prev.ServingCertificateArn, draining); err != nil {
			return reconcile.Result{}, err
		}
	}

	// Drain previous certificates once the current one is active on every proxy.
	if allActive {
		for old := range draining {
			for _, p := range proxies {
				if err := r.disassociate(ctx, cert, p.ProxyArn, old); err != nil {
					return reconcile.Result{}, err
				}
			}
			delete(draining, old)
		}
	} else if len(draining) > 0 {
		requeue = true
	}

	if err := r.writeStatus(ctx, cert, proxies, draining); err != nil {
		return reconcile.Result{}, err
	}
	if requeue {
		return reconcile.Result{RequeueAfter: r.requeueAfter}, nil
	}
	return reconcile.Result{}, nil
}

func (r *CertificateReconciler) reconcileDelete(ctx context.Context, cert *elbproxyv1alpha1.ELBProxyCertificate) (reconcile.Result, error) {
	if !controllerutil.ContainsFinalizer(cert, ELBProxyCertificateFinalizer) {
		return reconcile.Result{}, nil
	}
	// The Secret hook stops serving a certificate once it is being deleted, so listeners close
	// rather than reference a certificate being removed.
	draining := make(map[string]struct{}, len(cert.Status.DrainingCertificateArns))
	for _, old := range cert.Status.DrainingCertificateArns {
		draining[old] = struct{}{}
	}
	for _, p := range cert.Status.Proxies {
		if err := r.disassociateAll(ctx, cert, p.ProxyArn, cert.Spec.CertificateArn, p.ServingCertificateArn, draining); err != nil {
			return reconcile.Result{}, err
		}
	}
	controllerutil.RemoveFinalizer(cert, ELBProxyCertificateFinalizer)
	return reconcile.Result{}, r.client.Update(ctx, cert)
}

// disassociateAll removes the current, serving and draining certificates from the proxy.
func (r *CertificateReconciler) disassociateAll(ctx context.Context, cert *elbproxyv1alpha1.ELBProxyCertificate,
	proxyArn, current, serving string, draining map[string]struct{}) error {
	arns := []string{current, serving}
	for old := range draining {
		arns = append(arns, old)
	}
	slices.Sort(arns)
	for _, arn := range slices.Compact(arns) {
		if err := r.disassociate(ctx, cert, proxyArn, arn); err != nil {
			return err
		}
	}
	return nil
}

// disassociate removes one certificate from a proxy and records the outcome on cert.
func (r *CertificateReconciler) disassociate(ctx context.Context, cert *elbproxyv1alpha1.ELBProxyCertificate, proxyArn, certificateArn string) error {
	removed, err := r.certificates.Disassociate(ctx, proxyArn, certificateArn)
	if err != nil {
		r.recorder.Eventf(cert, corev1.EventTypeWarning, CertificateEventReasonDisassociationFailed,
			"Certificate %s could not be removed from proxy %s: %v", certificateArn, proxyArn, err)
		return err
	}
	if removed {
		r.recorder.Eventf(cert, corev1.EventTypeNormal, CertificateEventReasonDisassociated,
			"Certificate %s was removed from proxy %s", certificateArn, proxyArn)
	}
	return nil
}
