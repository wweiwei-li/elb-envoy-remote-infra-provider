// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package aws

import (
	"testing"

	elbproxytypes "github.com/aws/aws-sdk-go-v2/service/elbproxy/types"
	"github.com/stretchr/testify/assert"
)

const testCertificateArn = "arn:aws:acm:us-east-1:111122223333:certificate/one"

func TestToCertificateAssociation(t *testing.T) {
	tests := []struct {
		name string
		in   elbproxytypes.CertificateAssociation
		want CertificateAssociation
	}{
		{
			name: "populated association keeps the code and every reason in order",
			in: elbproxytypes.CertificateAssociation{
				CertificateArn: new(testCertificateArn),
				Status: &elbproxytypes.CertificateAssociationStatus{
					Code: elbproxytypes.CertificateAssociationStatusCodeAssociateFailed,
					Reasons: []elbproxytypes.CertificateAssociationStatusReason{
						{Code: new("CertificateNotFound"), Message: new("the certificate does not exist")},
						{Code: new("AccessDenied"), Message: new("the proxy role cannot read the certificate")},
					},
				},
			},
			want: CertificateAssociation{
				CertificateArn: testCertificateArn,
				Status: CertificateAssociationStatus{
					Code: CertificateAssociationStatusAssociateFailed,
					Reasons: []CertificateAssociationStatusReason{
						{Code: "CertificateNotFound", Message: "the certificate does not exist"},
						{Code: "AccessDenied", Message: "the proxy role cannot read the certificate"},
					},
				},
			},
		},
		{
			name: "nil status leaves the status empty",
			in:   elbproxytypes.CertificateAssociation{CertificateArn: new(testCertificateArn)},
			want: CertificateAssociation{CertificateArn: testCertificateArn},
		},
		{
			name: "nil ARN and nil reason fields become empty strings",
			in: elbproxytypes.CertificateAssociation{
				Status: &elbproxytypes.CertificateAssociationStatus{
					Code: elbproxytypes.CertificateAssociationStatusCodeAssociateInProgress,
					Reasons: []elbproxytypes.CertificateAssociationStatusReason{
						{},
						{Code: new("Pending")},
						{Message: new("waiting for the data plane")},
					},
				},
			},
			want: CertificateAssociation{
				Status: CertificateAssociationStatus{
					Code: CertificateAssociationStatusAssociateInProgress,
					Reasons: []CertificateAssociationStatusReason{
						{},
						{Code: "Pending"},
						{Message: "waiting for the data plane"},
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, toCertificateAssociation(tt.in))
		})
	}
}
