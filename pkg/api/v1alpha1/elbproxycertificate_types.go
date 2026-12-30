// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ELBProxyCertificateKind is the kind a Gateway listener's tls.certificateRefs uses to reference an
// ELBProxyCertificate.
const ELBProxyCertificateKind = "ELBProxyCertificate"

// CertificateConditionReady is the condition type reporting whether the certificate is usable.
const CertificateConditionReady = "Ready"

// Reasons reported on the Ready condition, on the certificate and on each proxy entry.
const (
	// CertificateReasonAssociated means the certificate is active on the proxy.
	CertificateReasonAssociated = "Associated"
	// CertificateReasonAssociationInProgress means the association was requested and is not active yet.
	CertificateReasonAssociationInProgress = "AssociationInProgress"
	// CertificateReasonAssociationFailed means the ELBProxy API reported the association as failed.
	CertificateReasonAssociationFailed = "AssociationFailed"
	// CertificateReasonProxyNotReady means the proxy serving the Gateway has no ARN yet.
	CertificateReasonProxyNotReady = "ProxyNotReady"
	// CertificateReasonNoConsumers means no Gateway listener references the certificate.
	CertificateReasonNoConsumers = "NoConsumers"
)

// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=elbpcert
// +kubebuilder:subresource:status
// +kubebuilder:storageversion
// +kubebuilder:printcolumn:name="Certificate",type=string,JSONPath=`.spec.certificateArn`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Reason",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].reason`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// ELBProxyCertificate makes an AWS Certificate Manager (ACM) certificate available to Gateway
// listeners served by ELB proxies.
//
// A listener references it from tls.certificateRefs by group and kind:
//
//	certificateRefs:
//	- group: gateway.elbproxy.aws
//	  kind: ELBProxyCertificate
//	  name: app-cert
//
// The controller associates the certificate with the proxy of every Gateway that references it.
// Envoy Gateway is given only the certificate ARN; the private key never enters the cluster.
type ELBProxyCertificate struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +kubebuilder:validation:Required
	Spec   ELBProxyCertificateSpec   `json:"spec"`
	Status ELBProxyCertificateStatus `json:"status,omitempty"`
}

// ELBProxyCertificateSpec defines the certificate to serve.
type ELBProxyCertificateSpec struct {
	// CertificateArn is the ARN of an ACM certificate in the same Region as the proxies.
	//
	// Changing it swaps the certificate: each proxy keeps serving the previous certificate until
	// the new one is active on every proxy, then the previous one is disassociated.
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=20
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^arn:[a-z-]+:acm:[a-z0-9-]+:[0-9]{12}:certificate/.+$`
	CertificateArn string `json:"certificateArn"`
}

// ELBProxyCertificateStatus reports where the certificate is associated.
type ELBProxyCertificateStatus struct {
	// Conditions describe the ELBProxyCertificate.
	//
	// Known condition types:
	//   - "Ready": True when spec.certificateArn is active on all proxies listed in Proxies,
	//     and False while any of them is not yet active, has failed, or when Proxies is empty.
	//     Each entry in Proxies has its own Ready condition for that proxy alone.
	//
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Atomic, not a map list: the natural key, gatewayRef, is a struct, and a listMapKey must be a
	// scalar field. Only the certificate controller writes this list, and it writes all of it.

	// Proxies reports the certificate on each proxy serving a Gateway that references it. A
	// listener serves only what is active on its own proxy.
	// At most 32 proxies are listed; listeners on Gateways beyond that stay closed.
	//
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=32
	Proxies []CertificateProxyStatus `json:"proxies,omitempty"`

	// DrainingCertificateArns are previous values of spec.certificateArn that are still associated
	// with a proxy and are disassociated once the current one is active everywhere.
	//
	// +optional
	// +listType=set
	DrainingCertificateArns []string `json:"drainingCertificateArns,omitempty"`

	// ObservedGeneration reflects the generation of the most recently observed ELBProxyCertificate.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// CertificateProxyStatus reports the certificate on one proxy.
type CertificateProxyStatus struct {
	// GatewayRef identifies the Gateway the proxy serves, or the GatewayClass for merged gateways,
	// as in ELBProxyConfiguration status.
	// +kubebuilder:validation:Required
	GatewayRef GatewayReference `json:"gatewayRef"`

	// ProxyArn is the ARN of the proxy. Empty until the proxy exists.
	// +optional
	ProxyArn string `json:"proxyArn,omitempty"`

	// ServingCertificateArn is the certificate the proxy's listeners use for this resource: the
	// current certificate once it is active, or during a swap the previous one. Empty while no
	// certificate is active, in which case those listeners close connections.
	// +optional
	ServingCertificateArn string `json:"servingCertificateArn,omitempty"`

	// Conditions describe spec.certificateArn on this proxy.
	//
	// Known condition types:
	//   - "Ready": True when spec.certificateArn is active on the proxy.
	//
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true

// ELBProxyCertificateList contains a list of ELBProxyCertificate.
type ELBProxyCertificateList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ELBProxyCertificate `json:"items"`
}
