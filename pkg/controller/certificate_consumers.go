// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"slices"

	"sigs.k8s.io/controller-runtime/pkg/client"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	elbproxyv1alpha1 "github.com/aws/elb-envoy-remote-infra-provider/pkg/api/v1alpha1"
	"github.com/aws/elb-envoy-remote-infra-provider/pkg/controller/eventhandlers"
	elbproxyutil "github.com/aws/elb-envoy-remote-infra-provider/pkg/util"
)

// consumingProxies returns the proxy keys serving Gateways whose listeners reference the
// certificate, sorted. A listener in another namespace counts only when a ReferenceGrant in the
// certificate's namespace allows it, as Envoy Gateway requires.
func (r *CertificateReconciler) consumingProxies(ctx context.Context, cert *elbproxyv1alpha1.ELBProxyCertificate) ([]string, error) {
	certKey := client.ObjectKeyFromObject(cert).String()

	grants := &gwapiv1.ReferenceGrantList{}
	if err := r.client.List(ctx, grants, client.InNamespace(cert.Namespace)); err != nil {
		return nil, err
	}
	permitted := func(fromKind, fromNamespace string) bool {
		return fromNamespace == cert.Namespace || certificateGrantAllows(grants.Items, fromKind, fromNamespace, cert.Name)
	}

	// The field index returns only the Gateways and ListenerSets whose listeners reference certKey.
	referencing := client.MatchingFields{eventhandlers.IndexKeyCertificateRef: certKey}
	var gatewayKeys []string
	gateways := &gwapiv1.GatewayList{}
	if err := r.client.List(ctx, gateways, referencing); err != nil {
		return nil, err
	}
	for i := range gateways.Items {
		gw := &gateways.Items[i]
		if permitted(elbproxyutil.KindGateway, gw.Namespace) {
			gatewayKeys = append(gatewayKeys, gw.Namespace+"/"+gw.Name)
		}
	}
	listenerSets := &gwapiv1.ListenerSetList{}
	if err := r.client.List(ctx, listenerSets, referencing); err != nil {
		return nil, err
	}
	for i := range listenerSets.Items {
		ls := &listenerSets.Items[i]
		gatewayKey := eventhandlers.ListenerSetGatewayKey(ls)
		if gatewayKey != "" && permitted(kindListenerSet, ls.Namespace) {
			gatewayKeys = append(gatewayKeys, gatewayKey)
		}
	}

	var proxyKeys []string
	for _, gatewayKey := range gatewayKeys {
		proxyKey := gatewayKey
		// A member of a merged GatewayClass is served by the class's proxy, whose infra is keyed by
		// the class name. Every Gateway's class is cached, so the class alone does not mean merged.
		if className, ok := r.cache.GetGatewayClass(gatewayKey); ok {
			if _, merged := r.cache.GetInfra(className); merged {
				proxyKey = className
			}
		}
		if !slices.Contains(proxyKeys, proxyKey) {
			proxyKeys = append(proxyKeys, proxyKey)
		}
	}
	slices.Sort(proxyKeys)
	if len(proxyKeys) > maxCertificateProxies {
		r.log.Info("certificate has more consumers than status can hold, extra listeners stay closed",
			"certificate", certKey, "proxies", len(proxyKeys), "max", maxCertificateProxies)
		proxyKeys = proxyKeys[:maxCertificateProxies]
	}
	return proxyKeys, nil
}

const kindListenerSet = "ListenerSet"

// certificateGrantAllows reports whether a ReferenceGrant lets a listener of fromKind in
// fromNamespace reference the named ELBProxyCertificate.
func certificateGrantAllows(grants []gwapiv1.ReferenceGrant, fromKind, fromNamespace, name string) bool {
	for _, g := range grants {
		fromOK := slices.ContainsFunc(g.Spec.From, func(f gwapiv1.ReferenceGrantFrom) bool {
			return string(f.Group) == gwapiv1.GroupName && string(f.Kind) == fromKind && string(f.Namespace) == fromNamespace
		})
		toOK := slices.ContainsFunc(g.Spec.To, func(to gwapiv1.ReferenceGrantTo) bool {
			return string(to.Group) == elbproxyv1alpha1.GroupVersion.Group &&
				string(to.Kind) == elbproxyv1alpha1.ELBProxyCertificateKind &&
				(to.Name == nil || string(*to.Name) == "" || string(*to.Name) == name)
		})
		if fromOK && toOK {
			return true
		}
	}
	return false
}
