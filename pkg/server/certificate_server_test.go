// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	egv1a1 "github.com/envoyproxy/gateway/api/v1alpha1"
	extpb "github.com/envoyproxy/gateway/proto/extension"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	elbproxyv1alpha1 "github.com/aws/elb-envoy-remote-infra-provider/pkg/api/v1alpha1"
	"github.com/aws/elb-envoy-remote-infra-provider/pkg/logging"
)

const (
	testCertificateArn  = "arn:aws:acm:us-east-1:111122223333:certificate/one"
	testCertificateArn2 = "arn:aws:acm:us-east-1:111122223333:certificate/two"
	testUnrelatedArn    = "arn:aws:acm:us-east-1:111122223333:certificate/unrelated"
)

var (
	testGatewayRef = elbproxyv1alpha1.GatewayReference{Kind: "Gateway", Namespace: "default", Name: "gw"}
	testClassRef   = elbproxyv1alpha1.GatewayReference{Kind: "GatewayClass", Name: "eg"}
)

func testCertificate(spec string, draining []string, proxies ...elbproxyv1alpha1.CertificateProxyStatus) *elbproxyv1alpha1.ELBProxyCertificate {
	return &elbproxyv1alpha1.ELBProxyCertificate{
		TypeMeta:   metav1.TypeMeta{APIVersion: elbproxyv1alpha1.GroupVersion.String(), Kind: elbproxyv1alpha1.ELBProxyCertificateKind},
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "app-cert"},
		Spec:       elbproxyv1alpha1.ELBProxyCertificateSpec{CertificateArn: spec},
		Status:     elbproxyv1alpha1.ELBProxyCertificateStatus{Proxies: proxies, DrainingCertificateArns: draining},
	}
}

func serving(ref elbproxyv1alpha1.GatewayReference, arn string) elbproxyv1alpha1.CertificateProxyStatus {
	return elbproxyv1alpha1.CertificateProxyStatus{GatewayRef: ref, ServingCertificateArn: arn}
}

func secretRequest(t *testing.T, obj any, proxyName string) *extpb.ResolveSecretRequest {
	t.Helper()
	raw, err := json.Marshal(obj)
	require.NoError(t, err)
	return &extpb.ResolveSecretRequest{SecretContext: &extpb.SecretExtensionContext{
		SecretResource: &extpb.ExtensionResource{UnstructuredBytes: raw},
		Proxy:          &extpb.ProxyInfra{Name: proxyName, Namespace: "envoy-gateway-system"},
	}}
}

func TestCertificateServer_ResolveSecret(t *testing.T) {
	// Right after spec.certificateArn changes, before the controller writes status for it.
	specChanged := testCertificate(testCertificateArn2, nil, serving(testGatewayRef, testCertificateArn))
	specChanged.Generation, specChanged.Status.ObservedGeneration = 2, 1
	unrelatedCurrent := testCertificate(testCertificateArn, nil, serving(testGatewayRef, testUnrelatedArn))
	unrelatedCurrent.Generation, unrelatedCurrent.Status.ObservedGeneration = 2, 2

	deleting := testCertificate(testCertificateArn, nil, serving(testGatewayRef, testCertificateArn))
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	deleting.Finalizers = []string{"gateway.elbproxy.aws/certificate-finalizer"}

	tests := []struct {
		name       string
		obj        any
		proxy      string
		wantArn    string
		wantReason string
	}{
		{
			name:    "active on the requesting proxy resolves to its ARN",
			obj:     testCertificate(testCertificateArn, nil, serving(testGatewayRef, testCertificateArn)),
			proxy:   "default/gw",
			wantArn: testCertificateArn,
		},
		{
			name:    "merged gateway proxy matches its GatewayClass entry",
			obj:     testCertificate(testCertificateArn, nil, serving(testClassRef, testCertificateArn)),
			proxy:   "eg",
			wantArn: testCertificateArn,
		},
		{
			name:    "during a swap the draining certificate keeps serving",
			obj:     testCertificate(testCertificateArn2, []string{testCertificateArn}, serving(testGatewayRef, testCertificateArn)),
			proxy:   "default/gw",
			wantArn: testCertificateArn,
		},
		{
			name:    "after a spec change the previous certificate keeps serving until status catches up",
			obj:     specChanged,
			proxy:   "default/gw",
			wantArn: testCertificateArn,
		},
		{
			name:       "unrelated serving ARN in up-to-date status is rejected",
			obj:        unrelatedCurrent,
			proxy:      "default/gw",
			wantReason: certificateReasonNotActive,
		},
		{
			name:       "no entry for the requesting proxy",
			obj:        testCertificate(testCertificateArn, nil, serving(testGatewayRef, testCertificateArn)),
			proxy:      "default/other",
			wantReason: certificateReasonNotActive,
		},
		{
			name:       "entry not serving yet",
			obj:        testCertificate(testCertificateArn, nil, serving(testGatewayRef, "")),
			proxy:      "default/gw",
			wantReason: certificateReasonNotActive,
		},
		{
			name:       "serving ARN that is neither current nor draining is rejected",
			obj:        testCertificate(testCertificateArn, nil, serving(testGatewayRef, testUnrelatedArn)),
			proxy:      "default/gw",
			wantReason: certificateReasonNotActive,
		},
		{
			name:       "certificate being deleted is not served",
			obj:        deleting,
			proxy:      "default/gw",
			wantReason: certificateReasonNotActive,
		},
		{
			name: "other kind is unsupported",
			obj: map[string]any{
				"apiVersion": "example.com/v1", "kind": "Other",
				"metadata": map[string]any{"namespace": "default", "name": "app-cert"},
			},
			proxy:      "default/gw",
			wantReason: certificateReasonUnsupportedRef,
		},
	}
	s := NewCertificateServer(logging.DefaultLogger(os.Stdout, egv1a1.LogLevelInfo))
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := s.ResolveSecret(context.Background(), secretRequest(t, tt.obj, tt.proxy))
			require.NoError(t, err)
			assert.Equal(t, tt.wantReason, resp.GetFailureReason())
			assert.Equal(t, tt.wantArn, resp.GetSdsSecretConfig().GetName())
			if tt.wantArn != "" {
				assert.Nil(t, resp.GetSdsSecretConfig().GetSdsConfig(), "the data plane resolves the ARN itself")
			}
		})
	}
}

func TestCertificateServer_ResolveSecretRejectsMalformedRequests(t *testing.T) {
	s := NewCertificateServer(logging.DefaultLogger(os.Stdout, egv1a1.LogLevelInfo))

	_, err := s.ResolveSecret(context.Background(), &extpb.ResolveSecretRequest{})
	assert.Error(t, err, "missing secret context")

	_, err = s.ResolveSecret(context.Background(), &extpb.ResolveSecretRequest{SecretContext: &extpb.SecretExtensionContext{}})
	assert.Error(t, err, "missing secret resource")

	_, err = s.ResolveSecret(context.Background(), &extpb.ResolveSecretRequest{SecretContext: &extpb.SecretExtensionContext{
		SecretResource: &extpb.ExtensionResource{UnstructuredBytes: []byte("{not json")},
	}})
	assert.ErrorContains(t, err, "decode secret resource", "malformed JSON")
}
