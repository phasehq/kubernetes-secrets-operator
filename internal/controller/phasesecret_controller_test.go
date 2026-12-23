package controller

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	phasev1 "github.com/phasehq/kubernetes-secrets-operator/api/v1alpha1"
	"github.com/phasehq/kubernetes-secrets-operator/internal/syncstate"
)

type fakePhaseClient struct {
	updatedAt time.Time
	secrets   map[string]string
	metaErr   error
	metaCalls int
	getCalls  int
}

func (f *fakePhaseClient) EnvironmentUpdatedAt(context.Context, string, string, string, string, string) (time.Time, error) {
	f.metaCalls++
	return f.updatedAt, f.metaErr
}

func (f *fakePhaseClient) GetSecrets(context.Context, string, string, string, string, string, string, string, bool) (map[string]string, error) {
	f.getCalls++
	return f.secrets, nil
}

func TestReconcileCreatesSecretRedeploysAndSkipsUnchanged(t *testing.T) {
	ctx := context.Background()
	scheme := testScheme(t)
	ps := testPhaseSecret()
	phase := &fakePhaseClient{
		updatedAt: time.Date(2026, 6, 14, 12, 0, 0, 0, time.UTC),
		secrets:   map[string]string{"API_KEY": "secret"},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(&ps, tokenSecret("app-a", "phase-service-token"), deployment("app-a", "web", "managed", map[string]string{"tier": "api"})).
		Build()
	reconciler := testReconciler(k8sClient, scheme, phase, t.TempDir())

	result, err := reconciler.Reconcile(ctx, requestFor(ps))
	if err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if result.RequeueAfter != defaultPollingInterval {
		t.Fatalf("RequeueAfter = %s, want %s", result.RequeueAfter, defaultPollingInterval)
	}

	var secret corev1.Secret
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: "managed", Namespace: "app-a"}, &secret); err != nil {
		t.Fatalf("managed secret was not created: %v", err)
	}
	if string(secret.Data["API_KEY"]) != "secret" {
		t.Fatalf("secret data = %q, want %q", string(secret.Data["API_KEY"]), "secret")
	}

	var patched appsv1.Deployment
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: "web", Namespace: "app-a"}, &patched); err != nil {
		t.Fatalf("deployment get error = %v", err)
	}
	if patched.Spec.Template.Annotations[redeployTimestamp] == "" {
		t.Fatal("deployment was not patched for redeploy")
	}

	if phase.metaCalls != 1 || phase.getCalls != 1 {
		t.Fatalf("phase calls after first reconcile = meta:%d get:%d, want 1/1", phase.metaCalls, phase.getCalls)
	}

	if _, err := reconciler.Reconcile(ctx, requestFor(ps)); err != nil {
		t.Fatalf("second Reconcile() error = %v", err)
	}
	if phase.metaCalls != 2 || phase.getCalls != 1 {
		t.Fatalf("unchanged reconcile should skip full fetch; got meta:%d get:%d", phase.metaCalls, phase.getCalls)
	}
}

func TestSpecChangeForcesSyncAndMetadataOnlyUpdate(t *testing.T) {
	ctx := context.Background()
	scheme := testScheme(t)
	ps := testPhaseSecret()
	phase := &fakePhaseClient{
		updatedAt: time.Date(2026, 6, 14, 12, 0, 0, 0, time.UTC),
		secrets:   map[string]string{"API_KEY": "secret"},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(&ps, tokenSecret("app-a", "phase-service-token")).
		Build()
	reconciler := testReconciler(k8sClient, scheme, phase, t.TempDir())

	if _, err := reconciler.Reconcile(ctx, requestFor(ps)); err != nil {
		t.Fatalf("first Reconcile() error = %v", err)
	}

	var updated phasev1.PhaseSecret
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: ps.Name, Namespace: ps.Namespace}, &updated); err != nil {
		t.Fatalf("PhaseSecret get error = %v", err)
	}
	updated.Spec.ManagedSecretReferences[0].Template = &phasev1.SecretTemplate{
		Metadata: &phasev1.SecretTemplateMetadata{
			Labels: map[string]string{"argocd.argoproj.io/secret-type": "cluster"},
		},
	}
	if err := k8sClient.Update(ctx, &updated); err != nil {
		t.Fatalf("PhaseSecret update error = %v", err)
	}

	if _, err := reconciler.Reconcile(ctx, requestFor(ps)); err != nil {
		t.Fatalf("second Reconcile() error = %v", err)
	}
	if phase.getCalls != 2 {
		t.Fatalf("spec change should force full fetch; got %d full fetches", phase.getCalls)
	}

	var secret corev1.Secret
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: "managed", Namespace: "app-a"}, &secret); err != nil {
		t.Fatalf("managed secret get error = %v", err)
	}
	if secret.Labels["argocd.argoproj.io/secret-type"] != "cluster" {
		t.Fatalf("metadata-only update did not apply labels: %#v", secret.Labels)
	}
}

func TestUpsertSecretPreservesExistingMetadataAndMergesTemplate(t *testing.T) {
	ctx := context.Background()
	scheme := testScheme(t)
	existing := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "managed",
			Namespace:   "secrets-a",
			Labels:      map[string]string{"existing": "keep"},
			Annotations: map[string]string{"existing": "keep"},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{"API_KEY": []byte("old")},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing).Build()
	reconciler := testReconciler(k8sClient, scheme, &fakePhaseClient{}, t.TempDir())

	changed, err := reconciler.upsertSecret(
		ctx,
		"managed",
		"secrets-a",
		corev1.SecretTypeOpaque,
		map[string][]byte{"API_KEY": []byte("new")},
		&phasev1.SecretTemplate{
			Metadata: &phasev1.SecretTemplateMetadata{
				Labels:      map[string]string{"managed": "true"},
				Annotations: map[string]string{"owner": "platform"},
			},
		},
	)
	if err != nil {
		t.Fatalf("upsertSecret() error = %v", err)
	}
	if !changed {
		t.Fatal("upsertSecret() changed = false, want true")
	}

	var secret corev1.Secret
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: "managed", Namespace: "secrets-a"}, &secret); err != nil {
		t.Fatalf("managed secret get error = %v", err)
	}
	if secret.Labels["existing"] != "keep" || secret.Labels["managed"] != "true" {
		t.Fatalf("labels were not preserved and merged: %#v", secret.Labels)
	}
	if secret.Annotations["existing"] != "keep" || secret.Annotations["owner"] != "platform" {
		t.Fatalf("annotations were not preserved and merged: %#v", secret.Annotations)
	}
	if string(secret.Data["API_KEY"]) != "new" {
		t.Fatalf("secret data = %q, want new", string(secret.Data["API_KEY"]))
	}
}

func TestUpsertSecretUpdateFailureDoesNotDeleteExistingSecret(t *testing.T) {
	ctx := context.Background()
	scheme := testScheme(t)
	existing := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "managed", Namespace: "secrets-a"},
		Type:       corev1.SecretTypeOpaque,
		Data:       map[string][]byte{"API_KEY": []byte("old")},
	}
	baseClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing).Build()
	wrappedClient := &failingUpdateClient{Client: baseClient}
	reconciler := testReconciler(wrappedClient, scheme, &fakePhaseClient{}, t.TempDir())

	changed, err := reconciler.upsertSecret(ctx, "managed", "secrets-a", corev1.SecretTypeOpaque, map[string][]byte{"API_KEY": []byte("new")}, nil)
	if err == nil {
		t.Fatal("upsertSecret() error = nil, want update error")
	}
	if changed {
		t.Fatal("upsertSecret() changed = true, want false")
	}
	if wrappedClient.deleteCalled {
		t.Fatal("upsertSecret() deleted existing secret after update failure")
	}

	var secret corev1.Secret
	if err := baseClient.Get(ctx, types.NamespacedName{Name: "managed", Namespace: "secrets-a"}, &secret); err != nil {
		t.Fatalf("existing secret was removed: %v", err)
	}
	if string(secret.Data["API_KEY"]) != "old" {
		t.Fatalf("existing secret data = %q, want old", string(secret.Data["API_KEY"]))
	}
}

func TestRedeployLabelSelectorNarrowsDeploymentScan(t *testing.T) {
	ctx := context.Background()
	scheme := testScheme(t)
	ps := testPhaseSecret()
	ps.Spec.RedeployLabelSelector = "tier=api"
	phase := &fakePhaseClient{
		updatedAt: time.Date(2026, 6, 14, 12, 0, 0, 0, time.UTC),
		secrets:   map[string]string{"API_KEY": "secret"},
	}

	selected := deployment("app-a", "selected", "managed", map[string]string{"tier": "api"})
	skipped := deployment("app-a", "skipped", "managed", map[string]string{"tier": "worker"})
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(&ps, tokenSecret("app-a", "phase-service-token"), selected, skipped).
		Build()
	reconciler := testReconciler(k8sClient, scheme, phase, t.TempDir())

	if _, err := reconciler.Reconcile(ctx, requestFor(ps)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	var gotSelected appsv1.Deployment
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: "selected", Namespace: "app-a"}, &gotSelected); err != nil {
		t.Fatalf("selected deployment get error = %v", err)
	}
	if gotSelected.Spec.Template.Annotations[redeployTimestamp] == "" {
		t.Fatal("selected deployment was not patched")
	}

	var gotSkipped appsv1.Deployment
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: "skipped", Namespace: "app-a"}, &gotSkipped); err != nil {
		t.Fatalf("skipped deployment get error = %v", err)
	}
	if gotSkipped.Spec.Template.Annotations[redeployTimestamp] != "" {
		t.Fatal("deployment outside redeployLabelSelector was patched")
	}
}

func TestReconcileContinuesPastFailingManagedReference(t *testing.T) {
	ctx := context.Background()
	scheme := testScheme(t)
	ps := testPhaseSecret()
	// The first reference fails to write; the second must still sync.
	ps.Spec.ManagedSecretReferences = []phasev1.ManagedSecretReference{
		{SecretName: "boom", SecretNamespace: "app-a", SecretType: string(corev1.SecretTypeOpaque)},
		{SecretName: "good", SecretNamespace: "app-a", SecretType: string(corev1.SecretTypeOpaque)},
	}
	phase := &fakePhaseClient{
		updatedAt: time.Date(2026, 6, 14, 12, 0, 0, 0, time.UTC),
		secrets:   map[string]string{"API_KEY": "secret"},
	}
	base := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(&ps, tokenSecret("app-a", "phase-service-token")).Build()
	k8sClient := &failingCreateClient{Client: base, failName: "boom"}
	reconciler := testReconciler(k8sClient, scheme, phase, t.TempDir())

	if _, err := reconciler.Reconcile(ctx, requestFor(ps)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}

	var good corev1.Secret
	if err := base.Get(ctx, types.NamespacedName{Name: "good", Namespace: "app-a"}, &good); err != nil {
		t.Fatalf("second managed secret was blocked by the first failure: %v", err)
	}
	var boom corev1.Secret
	if err := base.Get(ctx, types.NamespacedName{Name: "boom", Namespace: "app-a"}, &boom); err == nil {
		t.Fatal("failing managed secret should not have been created")
	}

	// Checkpoint must not advance while a reference fails: the next poll re-fetches.
	if _, err := reconciler.Reconcile(ctx, requestFor(ps)); err != nil {
		t.Fatalf("second Reconcile() error = %v", err)
	}
	if phase.getCalls != 2 {
		t.Fatalf("checkpoint should not advance while a reference fails; full fetches = %d, want 2", phase.getCalls)
	}
}

func TestCrossNamespaceReferences(t *testing.T) {
	tests := []struct {
		name            string
		allowFrom       string
		tokenNamespace  string
		targetNamespace string
		wantSynced      bool
	}{
		{name: "own namespace", tokenNamespace: "app-a", targetNamespace: "app-a", wantSynced: true},
		{name: "target elsewhere", tokenNamespace: "app-a", targetNamespace: "app-b"},
		{name: "token elsewhere", tokenNamespace: "app-b", targetNamespace: "app-a"},
		{name: "listing the referenced namespace grants nothing", allowFrom: "app-b", tokenNamespace: "app-b", targetNamespace: "app-b"},
		{name: "listed namespace", allowFrom: "platform, app-a", tokenNamespace: "app-b", targetNamespace: "app-b", wantSynced: true},
		{name: "wildcard", allowFrom: "*", tokenNamespace: "app-b", targetNamespace: "app-b", wantSynced: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := testScheme(t)
			ps := testPhaseSecret()
			ps.Spec.Authentication = &phasev1.Authentication{ServiceToken: &phasev1.ServiceTokenAuthentication{
				ServiceTokenSecretReference: &phasev1.ServiceTokenSecretReference{SecretName: "phase-service-token", SecretNamespace: tt.tokenNamespace},
			}}
			ps.Spec.ManagedSecretReferences[0].SecretNamespace = tt.targetNamespace
			existing := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "managed", Namespace: tt.targetNamespace},
				Type:       corev1.SecretTypeOpaque,
				Data:       map[string][]byte{"API_KEY": []byte("old")},
			}
			base := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(&ps, existing, tokenSecret(tt.tokenNamespace, "phase-service-token")).Build()
			k8sClient := interceptor.NewClient(base, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if !tt.wantSynced && key.Namespace != ps.Namespace {
						t.Errorf("read %s despite refusing it", key)
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			phase := &fakePhaseClient{updatedAt: time.Now(), secrets: map[string]string{"API_KEY": "new"}}
			recorder := record.NewFakeRecorder(10)
			reconciler := testReconciler(k8sClient, scheme, phase, t.TempDir())
			reconciler.RefusalRecorder = recorder
			reconciler.CrossNamespaceFrom = ParseNamespaces(tt.allowFrom)

			if _, err := reconciler.Reconcile(ctx, requestFor(ps)); err != nil {
				t.Fatalf("Reconcile() error = %v", err)
			}

			var got corev1.Secret
			if err := base.Get(ctx, client.ObjectKeyFromObject(existing), &got); err != nil {
				t.Fatalf("managed secret get error = %v", err)
			}
			if synced := string(got.Data["API_KEY"]) == "new"; synced != tt.wantSynced {
				t.Errorf("synced = %t, want %t", synced, tt.wantSynced)
			}
			if tt.wantSynced {
				return
			}
			if phase.metaCalls != 0 || phase.getCalls != 0 {
				t.Errorf("Phase was called for a refused reference: meta:%d get:%d", phase.metaCalls, phase.getCalls)
			}
			if len(recorder.Events) != 1 {
				t.Fatalf("events = %d, want one that covers every refused reference", len(recorder.Events))
			}
			event := <-recorder.Events
			for _, ref := range []types.NamespacedName{
				{Namespace: tt.tokenNamespace, Name: "phase-service-token"},
				{Namespace: tt.targetNamespace, Name: "managed"},
			} {
				if named, refused := strings.Contains(event, ref.String()), ref.Namespace != ps.Namespace; named != refused {
					t.Errorf("event = %q, names %s = %t, want %t", event, ref, named, refused)
				}
			}
			if !strings.Contains(event, "CrossNamespaceReferenceDenied") {
				t.Errorf("event = %q, want CrossNamespaceReferenceDenied", event)
			}
		})
	}
}

func TestRefusedReferenceDoesNotBlockTheRest(t *testing.T) {
	ctx := context.Background()
	scheme := testScheme(t)
	ps := testPhaseSecret()
	ps.Spec.ManagedSecretReferences = append(ps.Spec.ManagedSecretReferences,
		phasev1.ManagedSecretReference{SecretName: "managed", SecretNamespace: "app-b"})
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(&ps, tokenSecret("app-a", "phase-service-token")).Build()
	phase := &fakePhaseClient{updatedAt: time.Now(), secrets: map[string]string{"API_KEY": "secret"}}
	recorder := record.NewFakeRecorder(10)
	reconciler := testReconciler(k8sClient, scheme, phase, t.TempDir())
	reconciler.RefusalRecorder = recorder
	shared := record.NewFakeRecorder(10)
	reconciler.Recorder = shared

	for range 2 {
		if _, err := reconciler.Reconcile(ctx, requestFor(ps)); err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
	}

	var secret corev1.Secret
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: "managed", Namespace: "app-a"}, &secret); err != nil {
		t.Errorf("permitted reference was not synced: %v", err)
	}
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: "managed", Namespace: "app-b"}, &secret); err == nil {
		t.Error("refused reference was written")
	}
	// The refusal is reported on every poll but must not force a full fetch each time.
	if len(recorder.Events) != 2 {
		t.Errorf("events = %d, want one per reconcile", len(recorder.Events))
	}
	if len(shared.Events) != 0 {
		t.Error("refusals used the shared event source, where they crowd out other warnings")
	}
	if phase.getCalls != 1 {
		t.Errorf("full fetches = %d, want 1", phase.getCalls)
	}
}

func TestFailuresBeforeSyncAreReported(t *testing.T) {
	noKey := tokenSecret("app-a", "phase-service-token")
	noKey.Data = nil
	tests := []struct {
		name    string
		token   *corev1.Secret
		metaErr error
		want    string
	}{
		{name: "token Secret missing", token: tokenSecret("app-a", "other"), want: "ServiceTokenFailed"},
		{name: "token key missing", token: noKey, want: "ServiceTokenFailed"},
		{name: "Phase lookup fails", token: tokenSecret("app-a", "phase-service-token"), metaErr: errors.New("answer from phaseHost"), want: "FetchFailed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := testScheme(t)
			ps := testPhaseSecret()
			k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&ps, tt.token).Build()
			recorder := record.NewFakeRecorder(10)
			reconciler := testReconciler(k8sClient, scheme, &fakePhaseClient{metaErr: tt.metaErr}, t.TempDir())
			reconciler.Recorder = recorder

			if _, err := reconciler.Reconcile(context.Background(), requestFor(ps)); err != nil {
				t.Fatalf("Reconcile() error = %v", err)
			}
			if len(recorder.Events) != 1 {
				t.Fatalf("events = %d, want 1", len(recorder.Events))
			}
			event := <-recorder.Events
			if !strings.Contains(event, tt.want) {
				t.Errorf("event = %q, want %s", event, tt.want)
			}
			if tt.metaErr != nil && strings.Contains(event, tt.metaErr.Error()) {
				t.Errorf("event = %q, repeats what phaseHost answered", event)
			}
		})
	}
}

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("client-go scheme error = %v", err)
	}
	if err := phasev1.AddToScheme(scheme); err != nil {
		t.Fatalf("phase scheme error = %v", err)
	}
	return scheme
}

type failingUpdateClient struct {
	client.Client
	deleteCalled bool
}

func (c *failingUpdateClient) Update(context.Context, client.Object, ...client.UpdateOption) error {
	return errors.New("update failed")
}

func (c *failingUpdateClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	c.deleteCalled = true
	return c.Client.Delete(ctx, obj, opts...)
}

type failingCreateClient struct {
	client.Client
	failName string
}

func (c *failingCreateClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if obj.GetName() == c.failName {
		return errors.New("create failed")
	}
	return c.Client.Create(ctx, obj, opts...)
}

func testReconciler(k8sClient client.Client, scheme *runtime.Scheme, phase *fakePhaseClient, dir string) *PhaseSecretReconciler {
	return &PhaseSecretReconciler{
		Client:      k8sClient,
		Scheme:      scheme,
		Phase:       phase,
		Cache:       syncstate.New(filepath.Join(dir, "cache.json")),
		JitterRatio: 0,
	}
}

func testPhaseSecret() phasev1.PhaseSecret {
	return phasev1.PhaseSecret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "example",
			Namespace: "app-a",
			UID:       types.UID("uid"),
		},
		Spec: phasev1.PhaseSecretSpec{
			PhaseApp:    "test",
			PhaseAppEnv: "development",
			ManagedSecretReferences: []phasev1.ManagedSecretReference{
				{
					SecretName:      "managed",
					SecretNamespace: "app-a",
					SecretType:      string(corev1.SecretTypeOpaque),
				},
			},
		},
	}
}

func tokenSecret(namespace, name string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Data:       map[string][]byte{"token": []byte("pss_service:v2:test")},
	}
}

func deployment(namespace, name, secretName string, deploymentLabels map[string]string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   namespace,
			Labels:      deploymentLabels,
			Annotations: map[string]string{redeployAnnotation: "true"},
		},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name: "app",
							EnvFrom: []corev1.EnvFromSource{
								{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: secretName}}},
							},
						},
					},
				},
			},
		},
	}
}

func requestFor(ps phasev1.PhaseSecret) ctrl.Request {
	return ctrl.Request{NamespacedName: types.NamespacedName{Name: ps.Name, Namespace: ps.Namespace}}
}
