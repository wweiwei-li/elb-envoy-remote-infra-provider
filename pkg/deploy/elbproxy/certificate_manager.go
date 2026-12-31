// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package elbproxy

import (
	"context"
	"fmt"

	elbproxyaws "github.com/aws/elb-envoy-remote-infra-provider/pkg/aws"
	"github.com/aws/elb-envoy-remote-infra-provider/pkg/logging"
)

// CertificateManager associates ACM certificates with proxies and removes them.
//
//go:generate mockgen -copyright_file=../../../hack/boilerplate.mockgen.txt -destination certificate_manager_mock.go -package elbproxy github.com/aws/elb-envoy-remote-infra-provider/pkg/deploy/elbproxy CertificateManager
type CertificateManager interface {
	// Associate returns the certificate's association with the proxy, associating it only when none
	// exists, so calling it again for an associated certificate makes no change.
	Associate(ctx context.Context, proxyArn, certificateArn string) (*elbproxyaws.CertificateAssociation, error)
	// Disassociate removes the certificate from the proxy. removed is false when there was nothing to
	// remove: an empty ARN, or a proxy or association that no longer exists.
	Disassociate(ctx context.Context, proxyArn, certificateArn string) (removed bool, err error)
}

// NewDefaultCertificateManager constructs a new defaultCertificateManager.
func NewDefaultCertificateManager(client elbproxyaws.ELBProxyClient, logger logging.Logger) *defaultCertificateManager {
	return &defaultCertificateManager{
		client: client,
		logger: logger,
	}
}

var _ CertificateManager = &defaultCertificateManager{}

type defaultCertificateManager struct {
	client elbproxyaws.ELBProxyClient
	logger logging.Logger
}

func (m *defaultCertificateManager) Associate(ctx context.Context, proxyArn, certificateArn string) (*elbproxyaws.CertificateAssociation, error) {
	associations, err := m.client.ListCertificateAssociations(ctx, proxyArn)
	if err != nil {
		return nil, fmt.Errorf("list certificate associations for proxy %s: %w", proxyArn, err)
	}
	for i := range associations {
		if associations[i].CertificateArn == certificateArn {
			return &associations[i], nil
		}
	}
	association, err := m.client.AssociateCertificate(ctx, elbproxyaws.CertificateAssociationInput{
		ProxyIdentifier:       proxyArn,
		CertificateIdentifier: certificateArn,
	})
	if err != nil {
		return nil, fmt.Errorf("associate certificate %s with proxy %s: %w", certificateArn, proxyArn, err)
	}
	m.logger.Info("associated certificate", "proxy", proxyArn, "certificateArn", certificateArn)
	return association, nil
}

func (m *defaultCertificateManager) Disassociate(ctx context.Context, proxyArn, certificateArn string) (bool, error) {
	if proxyArn == "" || certificateArn == "" {
		return false, nil
	}
	err := m.client.DisassociateCertificate(ctx, elbproxyaws.CertificateAssociationInput{
		ProxyIdentifier:       proxyArn,
		CertificateIdentifier: certificateArn,
	})
	switch {
	case err == nil:
		m.logger.Info("disassociated certificate", "proxy", proxyArn, "certificateArn", certificateArn)
		return true, nil
	case isProxyNotFoundError(err):
		return false, nil
	default:
		return false, fmt.Errorf("disassociate certificate %s from proxy %s: %w", certificateArn, proxyArn, err)
	}
}
