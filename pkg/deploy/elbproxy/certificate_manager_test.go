// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package elbproxy

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/aws/smithy-go"
	egv1a1 "github.com/envoyproxy/gateway/api/v1alpha1"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	elbproxyaws "github.com/aws/elb-envoy-remote-infra-provider/pkg/aws"
	"github.com/aws/elb-envoy-remote-infra-provider/pkg/logging"
)

const (
	testCertificateProxyArn = "arn:aws:elasticloadbalancing:us-east-1:111122223333:proxy/p"
	testCertificateArn      = "arn:aws:acm:us-east-1:111122223333:certificate/one"
	testOtherCertificateArn = "arn:aws:acm:us-east-1:111122223333:certificate/two"
)

func newTestCertificateManager(t *testing.T) (*defaultCertificateManager, *elbproxyaws.MockELBProxyClient) {
	t.Helper()
	client := elbproxyaws.NewMockELBProxyClient(gomock.NewController(t))
	return NewDefaultCertificateManager(client, logging.DefaultLogger(os.Stdout, egv1a1.LogLevelInfo)), client
}

func association(arn string, code elbproxyaws.CertificateAssociationStatusCode) elbproxyaws.CertificateAssociation {
	return elbproxyaws.CertificateAssociation{CertificateArn: arn, Status: elbproxyaws.CertificateAssociationStatus{Code: code}}
}

func Test_defaultCertificateManager_Associate(t *testing.T) {
	ctx := context.Background()
	input := elbproxyaws.CertificateAssociationInput{ProxyIdentifier: testCertificateProxyArn, CertificateIdentifier: testCertificateArn}

	t.Run("existing association is returned without associating again", func(t *testing.T) {
		m, client := newTestCertificateManager(t)
		client.EXPECT().ListCertificateAssociations(gomock.Any(), testCertificateProxyArn).Return([]elbproxyaws.CertificateAssociation{
			association(testOtherCertificateArn, elbproxyaws.CertificateAssociationStatusActive),
			association(testCertificateArn, elbproxyaws.CertificateAssociationStatusAssociateInProgress),
		}, nil)

		got, err := m.Associate(ctx, testCertificateProxyArn, testCertificateArn)
		require.NoError(t, err)
		assert.Equal(t, testCertificateArn, got.CertificateArn)
		assert.Equal(t, elbproxyaws.CertificateAssociationStatusAssociateInProgress, got.Status.Code)
	})

	t.Run("missing association is created", func(t *testing.T) {
		m, client := newTestCertificateManager(t)
		created := association(testCertificateArn, elbproxyaws.CertificateAssociationStatusAssociateInProgress)
		client.EXPECT().ListCertificateAssociations(gomock.Any(), testCertificateProxyArn).Return([]elbproxyaws.CertificateAssociation{
			association(testOtherCertificateArn, elbproxyaws.CertificateAssociationStatusActive),
		}, nil)
		client.EXPECT().AssociateCertificate(gomock.Any(), input).Return(&created, nil)

		got, err := m.Associate(ctx, testCertificateProxyArn, testCertificateArn)
		require.NoError(t, err)
		assert.Equal(t, &created, got)
	})

	t.Run("list error is returned", func(t *testing.T) {
		m, client := newTestCertificateManager(t)
		client.EXPECT().ListCertificateAssociations(gomock.Any(), testCertificateProxyArn).Return(nil, errors.New("throttled"))

		_, err := m.Associate(ctx, testCertificateProxyArn, testCertificateArn)
		assert.ErrorContains(t, err, "list certificate associations")
	})

	t.Run("associate error is returned", func(t *testing.T) {
		m, client := newTestCertificateManager(t)
		client.EXPECT().ListCertificateAssociations(gomock.Any(), testCertificateProxyArn).Return(nil, nil)
		client.EXPECT().AssociateCertificate(gomock.Any(), input).Return(nil, errors.New("access denied"))

		_, err := m.Associate(ctx, testCertificateProxyArn, testCertificateArn)
		assert.ErrorContains(t, err, "associate certificate")
	})
}

func Test_defaultCertificateManager_Disassociate(t *testing.T) {
	ctx := context.Background()
	input := elbproxyaws.CertificateAssociationInput{ProxyIdentifier: testCertificateProxyArn, CertificateIdentifier: testCertificateArn}

	tests := []struct {
		name        string
		proxyArn    string
		certArn     string
		apiErr      error
		callsAPI    bool
		wantRemoved bool
		wantErr     string
	}{
		{name: "removed", proxyArn: testCertificateProxyArn, certArn: testCertificateArn, callsAPI: true, wantRemoved: true},
		{
			name: "already gone", proxyArn: testCertificateProxyArn, certArn: testCertificateArn, callsAPI: true,
			apiErr: &smithy.GenericAPIError{Code: "ResourceNotFoundException"},
		},
		{
			name: "other error", proxyArn: testCertificateProxyArn, certArn: testCertificateArn, callsAPI: true,
			apiErr: errors.New("throttled"), wantErr: "disassociate certificate",
		},
		{name: "empty proxy ARN", certArn: testCertificateArn},
		{name: "empty certificate ARN", proxyArn: testCertificateProxyArn},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, client := newTestCertificateManager(t)
			if tt.callsAPI {
				client.EXPECT().DisassociateCertificate(gomock.Any(), input).Return(tt.apiErr)
			}
			removed, err := m.Disassociate(ctx, tt.proxyArn, tt.certArn)
			if tt.wantErr != "" {
				assert.ErrorContains(t, err, tt.wantErr)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tt.wantRemoved, removed)
		})
	}
}
