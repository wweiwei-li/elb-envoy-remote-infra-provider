// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	elbproxyv1alpha1 "github.com/aws/elb-envoy-remote-infra-provider/pkg/api/v1alpha1"
	elbproxyaws "github.com/aws/elb-envoy-remote-infra-provider/pkg/aws"
)

// certificateStatusPatchAttempts bounds writeStatus retries on a resourceVersion conflict, as
// statusPatchAttempts does for ELBProxyConfiguration status.
const certificateStatusPatchAttempts = 5

// writeStatus patches the certificate's status from a fresh read, with a resourceVersion check,
// retrying on conflict.
func (r *CertificateReconciler) writeStatus(ctx context.Context, cert *elbproxyv1alpha1.ELBProxyCertificate,
	proxies []elbproxyv1alpha1.CertificateProxyStatus, draining map[string]struct{}) error {
	var err error
	for range certificateStatusPatchAttempts {
		if err = r.patchStatus(ctx, cert, slices.Clone(proxies), draining); !apierrors.IsConflict(err) {
			return err
		}
	}
	return err
}

func (r *CertificateReconciler) patchStatus(ctx context.Context, cert *elbproxyv1alpha1.ELBProxyCertificate,
	proxies []elbproxyv1alpha1.CertificateProxyStatus, draining map[string]struct{}) error {
	live := &elbproxyv1alpha1.ELBProxyCertificate{}
	if err := r.client.Get(ctx, client.ObjectKeyFromObject(cert), live); err != nil {
		return client.IgnoreNotFound(err)
	}
	// The status was computed for cert's generation. If the spec has changed since, writing it would
	// mark the new generation reconciled with results for the old one; the spec change requeues the
	// certificate, and that reconcile writes the status.
	if live.Generation != cert.Generation {
		return nil
	}
	base := live.DeepCopy()

	// Keep each proxy's condition transition time when its state is unchanged.
	for i := range proxies {
		for _, old := range live.Status.Proxies {
			if old.GatewayRef == proxies[i].GatewayRef {
				proxies[i].Conditions = mergeConditions(old.Conditions, proxies[i].Conditions)
			}
		}
	}
	live.Status.Proxies = proxies
	drainingArns := make([]string, 0, len(draining))
	for arn := range draining {
		drainingArns = append(drainingArns, arn)
	}
	slices.Sort(drainingArns)
	live.Status.DrainingCertificateArns = drainingArns
	live.Status.ObservedGeneration = cert.Generation
	status, reason, message := readyCondition(proxies)
	setCertificateCondition(&live.Status.Conditions, status, reason, message, cert.Generation)

	if apiequality.Semantic.DeepEqual(base.Status, live.Status) {
		return nil
	}
	err := r.client.Status().Patch(ctx, live, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// readyCondition summarizes the proxies: Ready when the certificate is active on all of them.
func readyCondition(proxies []elbproxyv1alpha1.CertificateProxyStatus) (metav1.ConditionStatus, string, string) {
	if len(proxies) == 0 {
		return metav1.ConditionFalse, elbproxyv1alpha1.CertificateReasonNoConsumers, "No Gateway listener references the certificate"
	}
	ready := 0
	reason := elbproxyv1alpha1.CertificateReasonAssociationInProgress
	for _, p := range proxies {
		c := meta.FindStatusCondition(p.Conditions, elbproxyv1alpha1.CertificateConditionReady)
		switch {
		case c != nil && c.Status == metav1.ConditionTrue:
			ready++
		case c != nil && c.Reason == elbproxyv1alpha1.CertificateReasonAssociationFailed:
			reason = elbproxyv1alpha1.CertificateReasonAssociationFailed
		}
	}
	message := fmt.Sprintf("The certificate is active on %d of %d proxies", ready, len(proxies))
	if ready == len(proxies) {
		return metav1.ConditionTrue, elbproxyv1alpha1.CertificateReasonAssociated, message
	}
	return metav1.ConditionFalse, reason, message
}

// setCertificateCondition sets the Ready condition.
func setCertificateCondition(conditions *[]metav1.Condition, status metav1.ConditionStatus, reason, message string, generation int64) {
	meta.SetStatusCondition(conditions, metav1.Condition{
		Type:               elbproxyv1alpha1.CertificateConditionReady,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: generation,
	})
}

// mergeConditions applies updates on top of existing so unchanged conditions keep their times.
func mergeConditions(existing, updates []metav1.Condition) []metav1.Condition {
	out := append([]metav1.Condition(nil), existing...)
	for _, c := range updates {
		meta.SetStatusCondition(&out, c)
	}
	return out
}

// readyChanged reports whether a proxy's Ready reason is new: the entry had no Ready condition, a
// different reason, or was computed for an earlier generation, such as before an ARN change.
func readyChanged(prev elbproxyv1alpha1.CertificateProxyStatus, reason string, generation int64) bool {
	c := meta.FindStatusCondition(prev.Conditions, elbproxyv1alpha1.CertificateConditionReady)
	return c == nil || c.Reason != reason || c.ObservedGeneration != generation
}

// previousServing returns the certificate a proxy served before, unless it is the current one,
// which is not active yet.
func previousServing(prev elbproxyv1alpha1.CertificateProxyStatus, current string) string {
	if prev.ServingCertificateArn == current {
		return ""
	}
	return prev.ServingCertificateArn
}

func associationCode(a *elbproxyaws.CertificateAssociation) elbproxyaws.CertificateAssociationStatusCode {
	if a == nil {
		return elbproxyaws.CertificateAssociationStatusAssociateInProgress
	}
	return a.Status.Code
}

func associationMessage(a *elbproxyaws.CertificateAssociation, fallback string) string {
	if a == nil || len(a.Status.Reasons) == 0 {
		return fallback
	}
	parts := make([]string, 0, len(a.Status.Reasons))
	for _, reason := range a.Status.Reasons {
		parts = append(parts, strings.TrimSpace(reason.Code+": "+reason.Message))
	}
	return strings.Join(parts, "; ")
}
