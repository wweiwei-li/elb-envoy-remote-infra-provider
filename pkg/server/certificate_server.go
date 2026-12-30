// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	extpb "github.com/envoyproxy/gateway/proto/extension"
	tlsv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/tls/v3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	elbproxyv1alpha1 "github.com/aws/elb-envoy-remote-infra-provider/pkg/api/v1alpha1"
	"github.com/aws/elb-envoy-remote-infra-provider/pkg/logging"
	elbproxyutil "github.com/aws/elb-envoy-remote-infra-provider/pkg/util"
)

const (
	// CertificateGRPCServer names the certificate extension service in logs.
	CertificateGRPCServer = "elbproxy-certificate-extension-server"

	// Failure reasons returned to Envoy Gateway, which logs them and leaves the certificate out.
	certificateReasonNotActive      = "CertificateNotActive"
	certificateReasonUnsupportedRef = "UnsupportedResource"
)

// CertificateServer implements Envoy Gateway's Secret hook for listener certificates that reference
// an ELBProxyCertificate.
//
// It answers with the ACM certificate ARN as the SDS secret name and no sds_config: the ELB proxy
// resolves the ARN itself. A certificate not active on the requesting proxy is reported with a failure reason,
// which makes Envoy Gateway close the listener until a later translation resolves it.
//
// The answer comes from the status.proxies entry for the requesting proxy, in the resource Envoy
// Gateway sends with the request. Envoy Gateway translates again when that status changes, and every
// replica sees the same status, so the hook needs no state of its own and does not call AWS.
type CertificateServer struct {
	extpb.UnimplementedEnvoyGatewayExtensionServer
	logger logging.Logger
}

// NewCertificateServer returns the certificate extension service. It is registered on the
// ELBProxyServer's socket; see ELBProxyServer.WithCertificateService.
func NewCertificateServer(logger logging.Logger) *CertificateServer {
	return &CertificateServer{logger: logger.WithName(CertificateGRPCServer)}
}

// ResolveSecret tells Envoy Gateway how Envoy obtains one listener certificate.
func (s *CertificateServer) ResolveSecret(_ context.Context, req *extpb.ResolveSecretRequest) (*extpb.ResolveSecretResponse, error) {
	secretCtx := req.GetSecretContext()
	if secretCtx == nil {
		return nil, errors.New("request has no secret context")
	}
	raw := secretCtx.GetSecretResource().GetUnstructuredBytes()
	if len(raw) == 0 {
		return nil, errors.New("request has no secret resource")
	}
	// Envoy Gateway sends the JSON of the object in its cache. Check the kind before decoding into
	// ELBProxyCertificate, so another kind is reported as unsupported rather than as a decode error.
	head := &metav1.PartialObjectMetadata{}
	if err := json.Unmarshal(raw, head); err != nil {
		return nil, fmt.Errorf("decode secret resource: %w", err)
	}
	certKey := head.Namespace + "/" + head.Name
	if gvk := head.GroupVersionKind(); gvk.Group != elbproxyv1alpha1.GroupVersion.Group || gvk.Kind != elbproxyv1alpha1.ELBProxyCertificateKind {
		return s.unresolved(certKey, "", certificateReasonUnsupportedRef,
			fmt.Sprintf("%s %s is not an %s", gvk.GroupKind(), certKey, elbproxyv1alpha1.ELBProxyCertificateKind)), nil
	}
	cert := &elbproxyv1alpha1.ELBProxyCertificate{}
	if err := json.Unmarshal(raw, cert); err != nil {
		return nil, fmt.Errorf("decode %s %s: %w", elbproxyv1alpha1.ELBProxyCertificateKind, certKey, err)
	}

	// The proxy name Envoy Gateway sends is the proxy key: a Gateway's "namespace/name", or the
	// GatewayClass name for merged gateways.
	proxyKey := secretCtx.GetProxy().GetName()
	if !cert.DeletionTimestamp.IsZero() {
		return s.unresolved(certKey, proxyKey, certificateReasonNotActive, "the certificate is being deleted"), nil
	}
	arn := servingCertificateArn(cert, proxyKey)
	if arn == "" {
		return s.unresolved(certKey, proxyKey, certificateReasonNotActive,
			fmt.Sprintf("the certificate is not active on the proxy for %s yet", proxyKey)), nil
	}
	s.logger.Info("resolved listener certificate", "certificate", certKey, "proxy", proxyKey, "certificateArn", arn)

	return &extpb.ResolveSecretResponse{SdsSecretConfig: &tlsv3.SdsSecretConfig{Name: arn}}, nil
}

// servingCertificateArn returns the certificate the proxy serves for cert, or "" if none.
//
// The serving ARN must be the current or a draining one, so a status that names an unrelated
// certificate is not served. Status written for an earlier generation predates a spec change the
// controller has not processed yet: it still describes what the proxy serves, so it is used as is
// rather than closing the listener until the controller catches up.
func servingCertificateArn(cert *elbproxyv1alpha1.ELBProxyCertificate, proxyKey string) string {
	for _, p := range cert.Status.Proxies {
		if elbproxyutil.ProxyKeyFromGatewayRef(p.GatewayRef) != proxyKey {
			continue
		}
		arn := p.ServingCertificateArn
		if arn == cert.Spec.CertificateArn || slices.Contains(cert.Status.DrainingCertificateArns, arn) ||
			cert.Status.ObservedGeneration != cert.Generation {
			return arn
		}
		return ""
	}
	return ""
}

func (s *CertificateServer) unresolved(certKey, proxyKey, reason, message string) *extpb.ResolveSecretResponse {
	s.logger.Info("certificate unresolved", "certificate", certKey, "proxy", proxyKey, "reason", reason, "message", message)
	return &extpb.ResolveSecretResponse{FailureReason: reason, FailureMessage: message}
}
