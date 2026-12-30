// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package controller

// Gateway events emitted by the ELBProxy Gateway extension.
const (
	// GatewayEventReasonFailedDeployModel is emitted when the extension fails to
	// build or deploy the proxy model to AWS (e.g. ELBProxy API error, subnet
	// resolution failure, throttling).
	GatewayEventReasonFailedDeployModel = "FailedDeployModel"

	// GatewayEventReasonSuccessfullyReconciled is emitted when a gateway is
	// successfully reconciled and the proxy infrastructure is up to date.
	GatewayEventReasonSuccessfullyReconciled = "SuccessfullyReconciled"

	// GatewayEventReasonWaitingForProxyDeletion is emitted while the gateway's previous
	// proxy is still being deleted; a new proxy is created once it is gone.
	GatewayEventReasonWaitingForProxyDeletion = "WaitingForProxyDeletion"
)

// ELBProxyCertificate events, emitted when a proxy's state for the certificate changes.
const (
	// CertificateEventReasonAssociated is emitted when the certificate becomes active on a proxy.
	CertificateEventReasonAssociated = "Associated"
	// CertificateEventReasonAssociationFailed is emitted when the ELBProxy API reports the
	// association with a proxy as failed.
	CertificateEventReasonAssociationFailed = "AssociationFailed"
	// CertificateEventReasonDisassociated is emitted when a certificate is removed from a proxy:
	// after a swap, when a Gateway stops using it, or on delete.
	CertificateEventReasonDisassociated = "Disassociated"
	// CertificateEventReasonDisassociationFailed is emitted when removing a certificate from a proxy
	// fails; the reconciler retries.
	CertificateEventReasonDisassociationFailed = "DisassociationFailed"
)
