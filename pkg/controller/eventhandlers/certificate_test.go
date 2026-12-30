// Copyright Amazon.com, Inc. or its affiliates. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package eventhandlers

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	elbproxyv1alpha1 "github.com/aws/elb-envoy-remote-infra-provider/pkg/api/v1alpha1"
)

func certificateTestClient(objs ...client.Object) client.Client {
	s := runtime.NewScheme()
	_ = gwapiv1.Install(s)
	_ = elbproxyv1alpha1.AddToScheme(s)
	return fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
}

func certificateRequest(namespace, name string) reconcile.Request {
	return reconcile.Request{NamespacedName: client.ObjectKey{Namespace: namespace, Name: name}}
}

func testELBProxyCertificate(namespace, name string) *elbproxyv1alpha1.ELBProxyCertificate {
	return &elbproxyv1alpha1.ELBProxyCertificate{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
}

func certificateRef(name, namespace string) gwapiv1.SecretObjectReference {
	group := gwapiv1.Group(elbproxyv1alpha1.GroupVersion.Group)
	kind := gwapiv1.Kind(elbproxyv1alpha1.ELBProxyCertificateKind)
	ref := gwapiv1.SecretObjectReference{Group: &group, Kind: &kind, Name: gwapiv1.ObjectName(name)}
	if namespace != "" {
		ns := gwapiv1.Namespace(namespace)
		ref.Namespace = &ns
	}
	return ref
}

func secretRef(name string) gwapiv1.SecretObjectReference {
	return gwapiv1.SecretObjectReference{Name: gwapiv1.ObjectName(name)}
}

func certificateGateway(labels map[string]string, refs ...gwapiv1.SecretObjectReference) *gwapiv1.Gateway {
	return &gwapiv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "gw", Labels: labels},
		Spec: gwapiv1.GatewaySpec{Listeners: []gwapiv1.Listener{
			{Name: "https", TLS: &gwapiv1.ListenerTLSConfig{CertificateRefs: refs}},
			{Name: "http"},
		}},
	}
}

// withTLSMode sets the TLS mode of the Gateway's https listener.
func withTLSMode(gw *gwapiv1.Gateway, mode gwapiv1.TLSModeType) *gwapiv1.Gateway {
	gw.Spec.Listeners[0].TLS.Mode = &mode
	return gw
}

func TestGatewayCertificates(t *testing.T) {
	tests := []struct {
		name string
		gw   *gwapiv1.Gateway
		want []string
	}{
		{
			name: "defaults to the Gateway's namespace, skips Secrets and duplicates",
			gw: certificateGateway(nil,
				certificateRef("a", ""), certificateRef("b", "certs"), certificateRef("a", ""), secretRef("plain-secret")),
			want: []string{"apps/a", "certs/b"},
		},
		{
			name: "explicit Terminate mode counts",
			gw:   withTLSMode(certificateGateway(nil, certificateRef("a", "")), gwapiv1.TLSModeTerminate),
			want: []string{"apps/a"},
		},
		{
			name: "Passthrough listener serves no certificate",
			gw:   withTLSMode(certificateGateway(nil, certificateRef("a", "")), gwapiv1.TLSModePassthrough),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, GatewayCertificates(tt.gw))
		})
	}
}

func TestEnqueueCertificatesForGatewayEvent(t *testing.T) {
	h := NewEnqueueCertificatesForGatewayEvent(testLogger())
	refA := certificateGateway(nil, certificateRef("a", ""))
	tests := []struct {
		name string
		send func(ctx context.Context, q *fakeQueue[reconcile.Request])
		want []reconcile.Request
	}{
		{
			name: "create enqueues referenced certificates",
			send: func(ctx context.Context, q *fakeQueue[reconcile.Request]) {
				h.Create(ctx, event.TypedCreateEvent[*gwapiv1.Gateway]{Object: refA}, q)
			},
			want: []reconcile.Request{certificateRequest("apps", "a")},
		},
		{
			name: "update enqueues certificates referenced before and after",
			send: func(ctx context.Context, q *fakeQueue[reconcile.Request]) {
				h.Update(ctx, event.TypedUpdateEvent[*gwapiv1.Gateway]{
					ObjectOld: refA, ObjectNew: certificateGateway(nil, certificateRef("b", "")),
				}, q)
			},
			want: []reconcile.Request{certificateRequest("apps", "a"), certificateRequest("apps", "b")},
		},
		{
			name: "update with unchanged references enqueues nothing",
			send: func(ctx context.Context, q *fakeQueue[reconcile.Request]) {
				h.Update(ctx, event.TypedUpdateEvent[*gwapiv1.Gateway]{
					ObjectOld: refA, ObjectNew: certificateGateway(map[string]string{"env": "prod"}, certificateRef("a", "")),
				}, q)
			},
		},
		{
			name: "switching the listener to Passthrough enqueues the certificate it stopped using",
			send: func(ctx context.Context, q *fakeQueue[reconcile.Request]) {
				h.Update(ctx, event.TypedUpdateEvent[*gwapiv1.Gateway]{
					ObjectOld: refA,
					ObjectNew: withTLSMode(certificateGateway(nil, certificateRef("a", "")), gwapiv1.TLSModePassthrough),
				}, q)
			},
			want: []reconcile.Request{certificateRequest("apps", "a")},
		},
		{
			name: "delete enqueues previously referenced certificates",
			send: func(ctx context.Context, q *fakeQueue[reconcile.Request]) {
				h.Delete(ctx, event.TypedDeleteEvent[*gwapiv1.Gateway]{Object: refA}, q)
			},
			want: []reconcile.Request{certificateRequest("apps", "a")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q := &fakeQueue[reconcile.Request]{}
			tt.send(context.Background(), q)
			assert.ElementsMatch(t, tt.want, q.items)
		})
	}
}

func certificateListenerSet(parent string, refs ...gwapiv1.SecretObjectReference) *gwapiv1.ListenerSet {
	return &gwapiv1.ListenerSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "ls"},
		Spec: gwapiv1.ListenerSetSpec{
			ParentRef: gwapiv1.ParentGatewayReference{Name: gwapiv1.ObjectName(parent)},
			Listeners: []gwapiv1.ListenerEntry{{Name: "https", TLS: &gwapiv1.ListenerTLSConfig{CertificateRefs: refs}}},
		},
		Status: gwapiv1.ListenerSetStatus{Conditions: []metav1.Condition{{
			Type: string(gwapiv1.ListenerSetConditionAccepted), Status: metav1.ConditionTrue,
		}}},
	}
}

func notAccepted(ls *gwapiv1.ListenerSet) *gwapiv1.ListenerSet {
	ls.Status.Conditions = nil
	return ls
}

func TestEnqueueCertificatesForListenerSetEvent_Update(t *testing.T) {
	h := NewEnqueueCertificatesForListenerSetEvent(testLogger())
	tests := []struct {
		name     string
		old, new *gwapiv1.ListenerSet
		want     []reconcile.Request
	}{
		{
			name: "references changed",
			old:  certificateListenerSet("gw", certificateRef("a", "")),
			new:  certificateListenerSet("gw", certificateRef("b", "")),
			want: []reconcile.Request{certificateRequest("apps", "a"), certificateRequest("apps", "b")},
		},
		{
			name: "parent Gateway changed",
			old:  certificateListenerSet("gw", certificateRef("a", "")),
			new:  certificateListenerSet("other", certificateRef("a", "")),
			want: []reconcile.Request{certificateRequest("apps", "a")},
		},
		{
			name: "accepted by its parent Gateway",
			old:  notAccepted(certificateListenerSet("gw", certificateRef("a", ""))),
			new:  certificateListenerSet("gw", certificateRef("a", "")),
			want: []reconcile.Request{certificateRequest("apps", "a")},
		},
		{
			name: "unchanged",
			old:  certificateListenerSet("gw", certificateRef("a", "")),
			new:  certificateListenerSet("gw", certificateRef("a", "")),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q := &fakeQueue[reconcile.Request]{}
			h.Update(context.Background(), event.TypedUpdateEvent[*gwapiv1.ListenerSet]{ObjectOld: tt.old, ObjectNew: tt.new}, q)
			assert.ElementsMatch(t, tt.want, q.items)
		})
	}
}

func certificateGrant(to ...gwapiv1.ReferenceGrantTo) *gwapiv1.ReferenceGrant {
	return &gwapiv1.ReferenceGrant{
		ObjectMeta: metav1.ObjectMeta{Namespace: "certs", Name: "allow"},
		Spec: gwapiv1.ReferenceGrantSpec{
			From: []gwapiv1.ReferenceGrantFrom{{Group: gwapiv1.GroupName, Kind: "Gateway", Namespace: "apps"}},
			To:   to,
		},
	}
}

func grantTo(name string) gwapiv1.ReferenceGrantTo {
	to := gwapiv1.ReferenceGrantTo{
		Group: gwapiv1.Group(elbproxyv1alpha1.GroupVersion.Group),
		Kind:  gwapiv1.Kind(elbproxyv1alpha1.ELBProxyCertificateKind),
	}
	if name != "" {
		n := gwapiv1.ObjectName(name)
		to.Name = &n
	}
	return to
}

func TestEnqueueCertificatesForReferenceGrantEvent(t *testing.T) {
	c := certificateTestClient(
		testELBProxyCertificate("certs", "a"), testELBProxyCertificate("certs", "b"), testELBProxyCertificate("apps", "c"))
	h := NewEnqueueCertificatesForReferenceGrantEvent(testLogger(), c)
	ctx := context.Background()

	tests := []struct {
		name  string
		grant *gwapiv1.ReferenceGrant
		want  []reconcile.Request
	}{
		{
			name:  "named grant enqueues that certificate",
			grant: certificateGrant(grantTo("a")),
			want:  []reconcile.Request{certificateRequest("certs", "a")},
		},
		{
			name:  "grant without a name enqueues every certificate in its namespace",
			grant: certificateGrant(grantTo("")),
			want:  []reconcile.Request{certificateRequest("certs", "a"), certificateRequest("certs", "b")},
		},
		{
			name:  "grant for another kind enqueues nothing",
			grant: certificateGrant(gwapiv1.ReferenceGrantTo{Kind: "Secret"}),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q := &fakeQueue[reconcile.Request]{}
			h.Create(ctx, event.TypedCreateEvent[*gwapiv1.ReferenceGrant]{Object: tt.grant}, q)
			assert.ElementsMatch(t, tt.want, q.items)
		})
	}

	t.Run("update enqueues certificates covered before and after", func(t *testing.T) {
		q := &fakeQueue[reconcile.Request]{}
		h.Update(ctx, event.TypedUpdateEvent[*gwapiv1.ReferenceGrant]{
			ObjectOld: certificateGrant(grantTo("a")), ObjectNew: certificateGrant(grantTo("b")),
		}, q)
		assert.ElementsMatch(t, []reconcile.Request{certificateRequest("certs", "a"), certificateRequest("certs", "b")}, q.items)
	})
	t.Run("update with an unchanged spec enqueues nothing", func(t *testing.T) {
		q := &fakeQueue[reconcile.Request]{}
		old, updated := certificateGrant(grantTo("a")), certificateGrant(grantTo("a"))
		updated.Labels = map[string]string{"team": "x"}
		h.Update(ctx, event.TypedUpdateEvent[*gwapiv1.ReferenceGrant]{ObjectOld: old, ObjectNew: updated}, q)
		assert.Empty(t, q.items)
	})
}

func TestEnqueueCertificatesForELBProxyConfigurationEvent_Update(t *testing.T) {
	c := certificateTestClient(testELBProxyCertificate("certs", "a"), testELBProxyCertificate("apps", "c"))
	h := NewEnqueueCertificatesForELBProxyConfigurationEvent(testLogger(), c)
	config := func(generation int64, proxyArn string) *elbproxyv1alpha1.ELBProxyConfiguration {
		return &elbproxyv1alpha1.ELBProxyConfiguration{
			ObjectMeta: metav1.ObjectMeta{Namespace: "envoy-gateway-system", Name: "config", Generation: generation},
			Status: elbproxyv1alpha1.ELBProxyConfigurationStatus{Proxies: []elbproxyv1alpha1.ProxyStatusEntry{{
				GatewayRef: elbproxyv1alpha1.GatewayReference{Namespace: "apps", Name: "gw"}, ProxyArn: proxyArn,
			}}},
		}
	}
	all := []reconcile.Request{certificateRequest("certs", "a"), certificateRequest("apps", "c")}
	tests := []struct {
		name     string
		old, new *elbproxyv1alpha1.ELBProxyConfiguration
		want     []reconcile.Request
	}{
		{name: "proxy ARN appeared", old: config(1, ""), new: config(1, "arn:proxy"), want: all},
		{name: "spec changed", old: config(1, "arn:proxy"), new: config(2, "arn:proxy"), want: all},
		{name: "unchanged", old: config(1, "arn:proxy"), new: config(1, "arn:proxy")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q := &fakeQueue[reconcile.Request]{}
			h.Update(context.Background(), event.TypedUpdateEvent[*elbproxyv1alpha1.ELBProxyConfiguration]{ObjectOld: tt.old, ObjectNew: tt.new}, q)
			assert.ElementsMatch(t, tt.want, q.items)
		})
	}
}

func TestIndexFuncCertificateRefs(t *testing.T) {
	assert.Equal(t, []string{"apps/a"}, IndexFuncCertificateRefs(certificateGateway(nil, certificateRef("a", ""), secretRef("s"))))
	assert.Equal(t, []string{"certs/b"}, IndexFuncCertificateRefs(certificateListenerSet("gw", certificateRef("b", "certs"))))
	assert.Nil(t, IndexFuncCertificateRefs(certificateGrant(grantTo("a"))), "other kinds are not indexed")
}
