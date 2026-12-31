// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	elbproxyv1alpha1 "github.com/aws/elb-envoy-remote-infra-provider/pkg/api/v1alpha1"
	elbproxyaws "github.com/aws/elb-envoy-remote-infra-provider/pkg/aws"
	"github.com/aws/elb-envoy-remote-infra-provider/pkg/controller/eventhandlers"
	"github.com/aws/elb-envoy-remote-infra-provider/pkg/infrastore"
)

const (
	testCertArn  = "arn:aws:acm:us-east-1:111122223333:certificate/one"
	testCertArn2 = "arn:aws:acm:us-east-1:111122223333:certificate/two"
	testProxyArn = "arn:aws:elasticloadbalancing:us-east-1:111122223333:proxy/gw"
)

// fakeCertificateELBProxy keeps certificate associations per proxy. New associations start in
// newCode; tests move them with setCode.
type fakeCertificateELBProxy struct {
	elbproxyaws.ELBProxyClient
	newCode       elbproxyaws.CertificateAssociationStatusCode
	associations  map[string]map[string]elbproxyaws.CertificateAssociationStatusCode
	associateCall int
}

func newFakeCertificateELBProxy() *fakeCertificateELBProxy {
	return &fakeCertificateELBProxy{
		newCode:      elbproxyaws.CertificateAssociationStatusAssociateInProgress,
		associations: map[string]map[string]elbproxyaws.CertificateAssociationStatusCode{},
	}
}

func (f *fakeCertificateELBProxy) setCode(proxyArn, certArn string, code elbproxyaws.CertificateAssociationStatusCode) {
	f.associations[proxyArn][certArn] = code
}

func (f *fakeCertificateELBProxy) AssociateCertificate(_ context.Context, in elbproxyaws.CertificateAssociationInput) (*elbproxyaws.CertificateAssociation, error) {
	f.associateCall++
	if f.associations[in.ProxyIdentifier] == nil {
		f.associations[in.ProxyIdentifier] = map[string]elbproxyaws.CertificateAssociationStatusCode{}
	}
	f.associations[in.ProxyIdentifier][in.CertificateIdentifier] = f.newCode
	return &elbproxyaws.CertificateAssociation{
		CertificateArn: in.CertificateIdentifier,
		Status:         elbproxyaws.CertificateAssociationStatus{Code: f.newCode},
	}, nil
}

func (f *fakeCertificateELBProxy) DisassociateCertificate(_ context.Context, in elbproxyaws.CertificateAssociationInput) error {
	if _, ok := f.associations[in.ProxyIdentifier][in.CertificateIdentifier]; !ok {
		return &smithy.GenericAPIError{Code: "ResourceNotFoundException"}
	}
	delete(f.associations[in.ProxyIdentifier], in.CertificateIdentifier)
	return nil
}

func (f *fakeCertificateELBProxy) ListCertificateAssociations(_ context.Context, proxyArn string) ([]elbproxyaws.CertificateAssociation, error) {
	var out []elbproxyaws.CertificateAssociation
	for arn, code := range f.associations[proxyArn] {
		out = append(out, elbproxyaws.CertificateAssociation{
			CertificateArn: arn,
			Status:         elbproxyaws.CertificateAssociationStatus{Code: code},
		})
	}
	return out, nil
}

type certificateTestEnv struct {
	client   client.Client
	elbProxy *fakeCertificateELBProxy
	cache    *infrastore.Cache
	rec      *CertificateReconciler
	events   *record.FakeRecorder
}

// drainEvents returns the events recorded so far, as "Type Reason".
func (e *certificateTestEnv) drainEvents() []string {
	var out []string
	for {
		select {
		case ev := <-e.events.Events:
			fields := strings.Fields(ev)
			out = append(out, fields[0]+" "+fields[1])
		default:
			return out
		}
	}
}

// newCertificateTestEnv attaches proxyKey to a configuration whose proxy has testProxyArn, unless
// proxyKey is empty.
func newCertificateTestEnv(t *testing.T, proxyKey string, ref elbproxyv1alpha1.GatewayReference, objs ...client.Object) *certificateTestEnv {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(watcherTestScheme()).WithObjects(objs...).
		WithStatusSubresource(&elbproxyv1alpha1.ELBProxyCertificate{}).
		WithIndex(&gwapiv1.Gateway{}, eventhandlers.IndexKeyCertificateRef, eventhandlers.IndexFuncCertificateRefs).
		WithIndex(&gwapiv1.ListenerSet{}, eventhandlers.IndexKeyCertificateRef, eventhandlers.IndexFuncCertificateRefs).
		Build()
	cache := infrastore.New()
	if proxyKey != "" {
		cache.SetELBProxyConfiguration("default/config", &elbproxyv1alpha1.ELBProxyConfiguration{
			Status: elbproxyv1alpha1.ELBProxyConfigurationStatus{
				Proxies: []elbproxyv1alpha1.ProxyStatusEntry{{GatewayRef: ref, ProxyArn: testProxyArn}},
			},
		})
		cache.SetEffectiveProxy(proxyKey, "default/config")
	}
	elbProxy := newFakeCertificateELBProxy()
	recorder := record.NewFakeRecorder(100)
	rec := NewCertificateReconciler(c, elbProxy, cache, watcherTestLogger())
	rec.recorder = recorder
	return &certificateTestEnv{
		client:   c,
		elbProxy: elbProxy,
		cache:    cache,
		rec:      rec,
		events:   recorder,
	}
}

func (e *certificateTestEnv) reconcile(t *testing.T) (reconcile.Result, *elbproxyv1alpha1.ELBProxyCertificate) {
	t.Helper()
	key := types.NamespacedName{Namespace: "default", Name: "app-cert"}
	res, err := e.rec.Reconcile(context.Background(), reconcile.Request{NamespacedName: key})
	require.NoError(t, err)
	cert := &elbproxyv1alpha1.ELBProxyCertificate{}
	if err := e.client.Get(context.Background(), key, cert); err != nil {
		return res, nil
	}
	return res, cert
}

func testCertificate(arn string) *elbproxyv1alpha1.ELBProxyCertificate {
	return &elbproxyv1alpha1.ELBProxyCertificate{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "app-cert"},
		Spec:       elbproxyv1alpha1.ELBProxyCertificateSpec{CertificateArn: arn},
	}
}

func testCertificateGateway(namespace string) *gwapiv1.Gateway {
	group := gwapiv1.Group(elbproxyv1alpha1.GroupVersion.Group)
	kind := gwapiv1.Kind(elbproxyv1alpha1.ELBProxyCertificateKind)
	certNamespace := gwapiv1.Namespace("default")
	return &gwapiv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "gw"},
		Spec: gwapiv1.GatewaySpec{
			GatewayClassName: "eg",
			Listeners: []gwapiv1.Listener{{
				Name:     "https",
				Port:     443,
				Protocol: gwapiv1.HTTPSProtocolType,
				TLS: &gwapiv1.ListenerTLSConfig{
					CertificateRefs: []gwapiv1.SecretObjectReference{{
						Group: &group, Kind: &kind, Name: "app-cert", Namespace: &certNamespace,
					}},
				},
			}},
		},
	}
}

var testGatewayRef = elbproxyv1alpha1.GatewayReference{Kind: "Gateway", Namespace: "default", Name: "gw"}

func proxyReason(t *testing.T, cert *elbproxyv1alpha1.ELBProxyCertificate) string {
	t.Helper()
	require.Len(t, cert.Status.Proxies, 1)
	c := meta.FindStatusCondition(cert.Status.Proxies[0].Conditions, elbproxyv1alpha1.CertificateConditionReady)
	require.NotNil(t, c)
	return c.Reason
}

func readyReason(t *testing.T, cert *elbproxyv1alpha1.ELBProxyCertificate) string {
	t.Helper()
	c := meta.FindStatusCondition(cert.Status.Conditions, elbproxyv1alpha1.CertificateConditionReady)
	require.NotNil(t, c)
	return c.Reason
}

func TestCertificateReconciler_PendingThenActive(t *testing.T) {
	env := newCertificateTestEnv(t, "default/gw", testGatewayRef, testCertificate(testCertArn), testCertificateGateway("default"))

	res, cert := env.reconcile(t)
	assert.Contains(t, cert.Finalizers, ELBProxyCertificateFinalizer)
	assert.Equal(t, elbproxyv1alpha1.CertificateReasonAssociationInProgress, proxyReason(t, cert))
	assert.Equal(t, testProxyArn, cert.Status.Proxies[0].ProxyArn)
	assert.Empty(t, cert.Status.Proxies[0].ServingCertificateArn)
	assert.NotZero(t, res.RequeueAfter, "an association in progress is checked again")
	assert.Empty(t, env.drainEvents(), "no event while the association is in progress")

	env.elbProxy.setCode(testProxyArn, testCertArn, elbproxyaws.CertificateAssociationStatusActive)
	res, cert = env.reconcile(t)
	assert.Equal(t, elbproxyv1alpha1.CertificateReasonAssociated, proxyReason(t, cert))
	assert.Equal(t, elbproxyv1alpha1.CertificateReasonAssociated, readyReason(t, cert))
	assert.Equal(t, testCertArn, cert.Status.Proxies[0].ServingCertificateArn)
	assert.Zero(t, res.RequeueAfter)
	assert.Equal(t, []string{"Normal Associated"}, env.drainEvents())

	env.reconcile(t)
	assert.Equal(t, 1, env.elbProxy.associateCall, "an existing association is not associated again")
	assert.Empty(t, env.drainEvents(), "a resync of an unchanged state records no event")
}

func TestCertificateReconciler_ArnSwapDrainsPrevious(t *testing.T) {
	env := newCertificateTestEnv(t, "default/gw", testGatewayRef, testCertificate(testCertArn), testCertificateGateway("default"))
	env.elbProxy.newCode = elbproxyaws.CertificateAssociationStatusActive
	_, cert := env.reconcile(t)
	require.Equal(t, testCertArn, cert.Status.Proxies[0].ServingCertificateArn)

	env.elbProxy.newCode = elbproxyaws.CertificateAssociationStatusAssociateInProgress
	cert.Spec.CertificateArn = testCertArn2
	require.NoError(t, env.client.Update(context.Background(), cert))

	_, cert = env.reconcile(t)
	assert.Equal(t, testCertArn, cert.Status.Proxies[0].ServingCertificateArn, "the old certificate serves while the new one associates")
	assert.Equal(t, []string{testCertArn}, cert.Status.DrainingCertificateArns)
	assert.Contains(t, env.elbProxy.associations[testProxyArn], testCertArn)

	env.elbProxy.setCode(testProxyArn, testCertArn2, elbproxyaws.CertificateAssociationStatusActive)
	_, cert = env.reconcile(t)
	assert.Equal(t, testCertArn2, cert.Status.Proxies[0].ServingCertificateArn)
	assert.Empty(t, cert.Status.DrainingCertificateArns)
	assert.NotContains(t, env.elbProxy.associations[testProxyArn], testCertArn, "the old certificate is disassociated")
	assert.Equal(t, []string{"Normal Associated", "Normal Associated", "Normal Disassociated"}, env.drainEvents(),
		"the first certificate, then the new one, then the previous one removed")
}

func TestCertificateReconciler_ConsumerRemoved(t *testing.T) {
	gw := testCertificateGateway("default")
	env := newCertificateTestEnv(t, "default/gw", testGatewayRef, testCertificate(testCertArn), gw)
	env.elbProxy.newCode = elbproxyaws.CertificateAssociationStatusActive
	env.reconcile(t)

	require.NoError(t, env.client.Delete(context.Background(), gw))
	_, cert := env.reconcile(t)
	assert.Empty(t, cert.Status.Proxies)
	assert.Empty(t, env.elbProxy.associations[testProxyArn])
}

func TestCertificateReconciler_Delete(t *testing.T) {
	env := newCertificateTestEnv(t, "default/gw", testGatewayRef, testCertificate(testCertArn), testCertificateGateway("default"))
	env.elbProxy.newCode = elbproxyaws.CertificateAssociationStatusActive
	_, cert := env.reconcile(t)

	require.NoError(t, env.client.Delete(context.Background(), cert))
	_, cert = env.reconcile(t)
	assert.Nil(t, cert, "the finalizer is removed and the object is gone")
	assert.Empty(t, env.elbProxy.associations[testProxyArn])
	assert.Equal(t, []string{"Normal Associated", "Normal Disassociated"}, env.drainEvents())
}

// knownProxyCertificate is a certificate whose status already shows it active on the Gateway's
// proxy, as after an earlier reconcile.
func knownProxyCertificate() *elbproxyv1alpha1.ELBProxyCertificate {
	cert := testCertificate(testCertArn)
	cert.Finalizers = []string{ELBProxyCertificateFinalizer}
	cert.Status.Proxies = []elbproxyv1alpha1.CertificateProxyStatus{{
		GatewayRef:            testGatewayRef,
		ProxyArn:              testProxyArn,
		ServingCertificateArn: testCertArn,
		Conditions: []metav1.Condition{{
			Type: elbproxyv1alpha1.CertificateConditionReady, Status: metav1.ConditionTrue,
			Reason: elbproxyv1alpha1.CertificateReasonAssociated, LastTransitionTime: metav1.Now(),
		}},
	}}
	return cert
}

// testCertificateListenerSet is a ListenerSet attached to default/gw whose listener references
// default/app-cert.
func testCertificateListenerSet() *gwapiv1.ListenerSet {
	group := gwapiv1.Group(elbproxyv1alpha1.GroupVersion.Group)
	kind := gwapiv1.Kind(elbproxyv1alpha1.ELBProxyCertificateKind)
	return &gwapiv1.ListenerSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "ls"},
		Spec: gwapiv1.ListenerSetSpec{
			ParentRef: gwapiv1.ParentGatewayReference{Name: "gw"},
			Listeners: []gwapiv1.ListenerEntry{{
				Name: "https", Port: 443, Protocol: gwapiv1.HTTPSProtocolType,
				TLS: &gwapiv1.ListenerTLSConfig{CertificateRefs: []gwapiv1.SecretObjectReference{{Group: &group, Kind: &kind, Name: "app-cert"}}},
			}},
		},
		Status: gwapiv1.ListenerSetStatus{Conditions: []metav1.Condition{{
			Type: string(gwapiv1.ListenerSetConditionAccepted), Status: metav1.ConditionTrue,
			Reason: "Accepted", LastTransitionTime: metav1.Now(),
		}}},
	}
}

// gatewayWithoutCertificate is default/gw with no TLS listener.
func gatewayWithoutCertificate() *gwapiv1.Gateway {
	gw := testCertificateGateway("default")
	gw.Spec.Listeners[0].TLS = nil
	return gw
}

// gatewayWithOtherCertificate is default/other, referencing default/other-cert.
func gatewayWithOtherCertificate() *gwapiv1.Gateway {
	gw := testCertificateGateway("default")
	gw.Name = "other"
	gw.Spec.Listeners[0].TLS.CertificateRefs[0].Name = "other-cert"
	return gw
}

// passthroughGateway is default/gw with its listener set to TLS Passthrough, which serves no
// certificate.
func passthroughGateway() *gwapiv1.Gateway {
	gw := testCertificateGateway("default")
	mode := gwapiv1.TLSModePassthrough
	gw.Spec.Listeners[0].TLS.Mode = &mode
	return gw
}

// grantFromApps lets Gateways in the apps namespace reference ELBProxyCertificates in default.
func grantFromApps() *gwapiv1.ReferenceGrant {
	return &gwapiv1.ReferenceGrant{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "allow-apps"},
		Spec: gwapiv1.ReferenceGrantSpec{
			From: []gwapiv1.ReferenceGrantFrom{{Group: gwapiv1.GroupName, Kind: "Gateway", Namespace: "apps"}},
			To: []gwapiv1.ReferenceGrantTo{{
				Group: gwapiv1.Group(elbproxyv1alpha1.GroupVersion.Group),
				Kind:  gwapiv1.Kind(elbproxyv1alpha1.ELBProxyCertificateKind),
			}},
		},
	}
}

// TestCertificateReconciler_Reconcile covers outcomes of a single reconcile. Flows across several
// reconciles (activation, ARN swap, removing a consumer, delete) have their own tests.
func TestCertificateReconciler_Reconcile(t *testing.T) {
	appsRef := elbproxyv1alpha1.GatewayReference{Kind: "Gateway", Namespace: "apps", Name: "gw"}
	classRef := elbproxyv1alpha1.GatewayReference{Kind: "GatewayClass", Name: "eg"}

	tests := []struct {
		name    string
		objects []client.Object
		// proxyKey is attached in the cache to a configuration whose proxy is testProxyArn under
		// proxyRef; empty means the cache has no proxy ARN.
		proxyKey string
		proxyRef elbproxyv1alpha1.GatewayReference
		setup    func(env *certificateTestEnv)
		newCode  elbproxyaws.CertificateAssociationStatusCode

		wantProxies   []elbproxyv1alpha1.GatewayReference
		wantReason    string // Ready reason of the first proxy entry
		wantServing   string // servingCertificateArn of the first proxy entry
		wantReady     string // top-level Ready reason
		wantRequeue   bool
		wantAssociate int
		wantEvents    []string
	}{
		{
			name:          "association failed",
			objects:       []client.Object{testCertificate(testCertArn), testCertificateGateway("default")},
			proxyKey:      "default/gw",
			proxyRef:      testGatewayRef,
			newCode:       elbproxyaws.CertificateAssociationStatusAssociateFailed,
			wantProxies:   []elbproxyv1alpha1.GatewayReference{testGatewayRef},
			wantReason:    elbproxyv1alpha1.CertificateReasonAssociationFailed,
			wantReady:     elbproxyv1alpha1.CertificateReasonAssociationFailed,
			wantAssociate: 1,
			wantEvents:    []string{"Warning AssociationFailed"},
		},
		{
			name:        "proxy does not exist yet",
			objects:     []client.Object{testCertificate(testCertArn), testCertificateGateway("default")},
			wantProxies: []elbproxyv1alpha1.GatewayReference{testGatewayRef},
			wantReason:  elbproxyv1alpha1.CertificateReasonProxyNotReady,
			wantReady:   elbproxyv1alpha1.CertificateReasonAssociationInProgress,
			wantRequeue: true,
		},
		{
			name:        "cache miss for a known proxy keeps its entry serving",
			objects:     []client.Object{knownProxyCertificate(), testCertificateGateway("default")},
			wantProxies: []elbproxyv1alpha1.GatewayReference{testGatewayRef},
			wantReason:  elbproxyv1alpha1.CertificateReasonAssociated,
			wantServing: testCertArn,
			wantReady:   elbproxyv1alpha1.CertificateReasonAssociated,
			wantRequeue: true,
		},
		{
			name:      "no listener references the certificate",
			objects:   []client.Object{testCertificate(testCertArn), gatewayWithOtherCertificate()},
			proxyKey:  "default/gw",
			proxyRef:  testGatewayRef,
			wantReady: elbproxyv1alpha1.CertificateReasonNoConsumers,
		},
		{
			name:      "Passthrough listener is not a consumer",
			objects:   []client.Object{testCertificate(testCertArn), passthroughGateway()},
			proxyKey:  "default/gw",
			proxyRef:  testGatewayRef,
			wantReady: elbproxyv1alpha1.CertificateReasonNoConsumers,
		},
		{
			name:      "listener in another namespace without a ReferenceGrant",
			objects:   []client.Object{testCertificate(testCertArn), testCertificateGateway("apps")},
			proxyKey:  "apps/gw",
			proxyRef:  appsRef,
			wantReady: elbproxyv1alpha1.CertificateReasonNoConsumers,
		},
		{
			name:          "listener in another namespace with a ReferenceGrant",
			objects:       []client.Object{testCertificate(testCertArn), testCertificateGateway("apps"), grantFromApps()},
			proxyKey:      "apps/gw",
			proxyRef:      appsRef,
			newCode:       elbproxyaws.CertificateAssociationStatusActive,
			wantProxies:   []elbproxyv1alpha1.GatewayReference{appsRef},
			wantReason:    elbproxyv1alpha1.CertificateReasonAssociated,
			wantServing:   testCertArn,
			wantReady:     elbproxyv1alpha1.CertificateReasonAssociated,
			wantAssociate: 1,
			wantEvents:    []string{"Normal Associated"},
		},
		{
			name:          "Gateway with its own proxy keeps its key although its class is cached",
			objects:       []client.Object{testCertificate(testCertArn), testCertificateGateway("default")},
			proxyKey:      "default/gw",
			proxyRef:      testGatewayRef,
			setup:         func(env *certificateTestEnv) { env.cache.SetGatewayClass("default/gw", "eg") },
			newCode:       elbproxyaws.CertificateAssociationStatusActive,
			wantProxies:   []elbproxyv1alpha1.GatewayReference{testGatewayRef},
			wantReason:    elbproxyv1alpha1.CertificateReasonAssociated,
			wantServing:   testCertArn,
			wantReady:     elbproxyv1alpha1.CertificateReasonAssociated,
			wantAssociate: 1,
			wantEvents:    []string{"Normal Associated"},
		},
		{
			name:     "merged gateway is served by its GatewayClass proxy",
			objects:  []client.Object{testCertificate(testCertArn), testCertificateGateway("default")},
			proxyKey: "eg",
			proxyRef: classRef,
			setup: func(env *certificateTestEnv) {
				env.cache.SetGatewayClass("default/gw", "eg")
				env.cache.SetInfra("eg", makeWireInfra())
			},
			newCode:       elbproxyaws.CertificateAssociationStatusActive,
			wantProxies:   []elbproxyv1alpha1.GatewayReference{classRef},
			wantReason:    elbproxyv1alpha1.CertificateReasonAssociated,
			wantServing:   testCertArn,
			wantReady:     elbproxyv1alpha1.CertificateReasonAssociated,
			wantAssociate: 1,
			wantEvents:    []string{"Normal Associated"},
		},
		{
			name: "ListenerSet counts for its parent Gateway; other Gateways do not",
			objects: []client.Object{
				testCertificate(testCertArn), testCertificateListenerSet(), gatewayWithoutCertificate(), gatewayWithOtherCertificate(),
			},
			proxyKey:      "default/gw",
			proxyRef:      testGatewayRef,
			newCode:       elbproxyaws.CertificateAssociationStatusActive,
			wantProxies:   []elbproxyv1alpha1.GatewayReference{testGatewayRef},
			wantReason:    elbproxyv1alpha1.CertificateReasonAssociated,
			wantServing:   testCertArn,
			wantReady:     elbproxyv1alpha1.CertificateReasonAssociated,
			wantAssociate: 1,
			wantEvents:    []string{"Normal Associated"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newCertificateTestEnv(t, tt.proxyKey, tt.proxyRef, tt.objects...)
			if tt.setup != nil {
				tt.setup(env)
			}
			if tt.newCode != "" {
				env.elbProxy.newCode = tt.newCode
			}

			res, cert := env.reconcile(t)

			var refs []elbproxyv1alpha1.GatewayReference
			for _, p := range cert.Status.Proxies {
				refs = append(refs, p.GatewayRef)
			}
			assert.Equal(t, tt.wantProxies, refs)
			if len(tt.wantProxies) > 0 {
				assert.Equal(t, tt.wantReason, proxyReason(t, cert))
				assert.Equal(t, tt.wantServing, cert.Status.Proxies[0].ServingCertificateArn)
			}
			assert.Equal(t, tt.wantReady, readyReason(t, cert))
			assert.Equal(t, tt.wantRequeue, res.RequeueAfter != 0, "requeue")
			assert.Equal(t, tt.wantAssociate, env.elbProxy.associateCall, "AssociateCertificate calls")
			assert.Equal(t, tt.wantEvents, env.drainEvents())

			env.reconcile(t)
			assert.Empty(t, env.drainEvents(), "a resync of the same state records no event")
			assert.Equal(t, tt.wantAssociate, env.elbProxy.associateCall, "a resync does not associate again")
		})
	}
}

func TestCertificateReconciler_StatusPatchErrors(t *testing.T) {
	tests := []struct {
		name       string
		patchErr   func(attempt int) error
		wantErr    bool
		wantStatus bool
	}{
		{
			name: "conflict is retried",
			patchErr: func(attempt int) error {
				if attempt == 1 {
					return apierrors.NewConflict(schema.GroupResource{Resource: "elbproxycertificates"}, "app-cert", errors.New("stale"))
				}
				return nil
			},
			wantStatus: true,
		},
		{
			name: "object deleted before the patch is not an error",
			patchErr: func(int) error {
				return apierrors.NewNotFound(schema.GroupResource{Resource: "elbproxycertificates"}, "app-cert")
			},
		},
		{
			name: "conflict on every attempt is returned",
			patchErr: func(int) error {
				return apierrors.NewConflict(schema.GroupResource{Resource: "elbproxycertificates"}, "app-cert", errors.New("stale"))
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newCertificateTestEnv(t, "default/gw", testGatewayRef, testCertificate(testCertArn), testCertificateGateway("default"))
			env.elbProxy.newCode = elbproxyaws.CertificateAssociationStatusActive
			attempts := 0
			env.rec.client = interceptor.NewClient(env.client.(client.WithWatch), interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					attempts++
					if err := tt.patchErr(attempts); err != nil {
						return err
					}
					return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
				},
			})

			_, err := env.rec.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "app-cert"}})
			if tt.wantErr {
				assert.Error(t, err)
				assert.Equal(t, certificateStatusPatchAttempts, attempts)
				return
			}
			require.NoError(t, err)
			cert := &elbproxyv1alpha1.ELBProxyCertificate{}
			require.NoError(t, env.client.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "app-cert"}, cert))
			assert.Equal(t, tt.wantStatus, len(cert.Status.Proxies) == 1)
		})
	}
}

func TestCertificateReconciler_SpecChangedDuringStatusRetry(t *testing.T) {
	env := newCertificateTestEnv(t, "default/gw", testGatewayRef, testCertificate(testCertArn), testCertificateGateway("default"))
	env.elbProxy.newCode = elbproxyaws.CertificateAssociationStatusActive
	key := types.NamespacedName{Namespace: "default", Name: "app-cert"}
	attempts := 0
	env.rec.client = interceptor.NewClient(env.client.(client.WithWatch), interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			attempts++
			if attempts == 1 {
				// The spec changes after the reconcile read it, then the first patch conflicts.
				live := &elbproxyv1alpha1.ELBProxyCertificate{}
				require.NoError(t, c.Get(ctx, key, live))
				live.Spec.CertificateArn = testCertArn2
				live.Generation++
				require.NoError(t, c.Update(ctx, live))
				return apierrors.NewConflict(schema.GroupResource{Resource: "elbproxycertificates"}, key.Name, errors.New("stale"))
			}
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	})

	_, err := env.rec.Reconcile(context.Background(), reconcile.Request{NamespacedName: key})
	require.NoError(t, err)

	cert := &elbproxyv1alpha1.ELBProxyCertificate{}
	require.NoError(t, env.client.Get(context.Background(), key, cert))
	assert.Equal(t, 1, attempts, "the retry does not patch status computed for the old spec")
	assert.NotEqual(t, cert.Generation, cert.Status.ObservedGeneration, "the new generation is not marked reconciled")
	assert.Empty(t, cert.Status.Proxies)
}

// TestCertificateReconciler_SpecChangedBeforeStatusRead covers a spec change from ARN A to B that
// lands after the reconcile read the certificate and before it reads it again to write status. The
// status must stay as it was, still serving A at its old generation, so the hook keeps serving A
// until a reconcile for B writes status, rather than closing the listener.
func TestCertificateReconciler_SpecChangedBeforeStatusRead(t *testing.T) {
	cert := knownProxyCertificate()
	cert.Generation = 1
	cert.Status.ObservedGeneration = 1
	env := newCertificateTestEnv(t, "default/gw", testGatewayRef, cert, testCertificateGateway("default"))
	env.elbProxy.newCode = elbproxyaws.CertificateAssociationStatusActive
	env.elbProxy.associations[testProxyArn] = map[string]elbproxyaws.CertificateAssociationStatusCode{
		testCertArn: elbproxyaws.CertificateAssociationStatusActive,
	}
	key := types.NamespacedName{Namespace: "default", Name: "app-cert"}
	gets, patches := 0, 0
	env.rec.client = interceptor.NewClient(env.client.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*elbproxyv1alpha1.ELBProxyCertificate); ok {
				gets++
				if gets == 2 {
					// The second read is the status write's; the spec moves to B just before it.
					live := &elbproxyv1alpha1.ELBProxyCertificate{}
					require.NoError(t, c.Get(ctx, k, live))
					live.Spec.CertificateArn = testCertArn2
					live.Generation++
					require.NoError(t, c.Update(ctx, live))
				}
			}
			return c.Get(ctx, k, obj, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			patches++
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	})

	_, err := env.rec.Reconcile(context.Background(), reconcile.Request{NamespacedName: key})
	require.NoError(t, err)

	got := &elbproxyv1alpha1.ELBProxyCertificate{}
	require.NoError(t, env.client.Get(context.Background(), key, got))
	require.Equal(t, 2, gets, "the spec changed between the reconcile read and the status read")
	assert.Zero(t, patches, "status computed for A is not written once the spec is B")
	assert.Equal(t, testCertArn2, got.Spec.CertificateArn)
	assert.Equal(t, int64(1), got.Status.ObservedGeneration, "status still describes generation 1")
	require.Len(t, got.Status.Proxies, 1)
	assert.Equal(t, testCertArn, got.Status.Proxies[0].ServingCertificateArn, "A keeps serving until B is reconciled")
}
