/*
Copyright 2026 The Karpenter GCP Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package csr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	certv1 "k8s.io/api/certificates/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"

	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/apis/v1alpha1"
	"github.com/karpenter-gcp/karpenter-provider-gcp/pkg/providers/instance"
)

func TestReconcileDoesNotReapproveDecidedRequests(t *testing.T) {
	for _, tt := range []struct {
		name    string
		decided func(*certv1.CertificateSigningRequest)
	}{
		{
			name: "approved",
			decided: func(request *certv1.CertificateSigningRequest) {
				request.Status.Conditions = []certv1.CertificateSigningRequestCondition{{Type: certv1.CertificateApproved, Status: "True", Reason: "ExistingDecision"}}
			},
		},
		{
			name: "denied",
			decided: func(request *certv1.CertificateSigningRequest) {
				request.Status.Conditions = []certv1.CertificateSigningRequestCondition{{Type: certv1.CertificateDenied, Status: "True", Reason: "ExistingDecision"}}
			},
		},
		{
			// A request that already holds a certificate must never be approved again,
			// even when no terminal condition was recorded.
			name: "already issued",
			decided: func(request *certv1.CertificateSigningRequest) {
				request.Status.Certificate = []byte("issued-certificate")
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			request := bootstrapCSR(nodeRequest(t, attestationVM.Name))
			tt.decided(request)
			api, double := newKubeAPIDouble(t)
			double.sarAllowed = true
			controller := newTestController(t, api, identityProviderFunc(func(context.Context, string, string) (*instance.InstanceIncarnation, error) {
				return liveIncarnation(), nil
			}))
			controller.client = &csrReadClient{claims: []karpv1.NodeClaim{claimForFixture(t, "pending")}}

			_, err := controller.Reconcile(context.Background(), request)
			require.NoError(t, err)
			require.Empty(t, double.recordedApprovals())
			require.Empty(t, double.recordedReviews(), "a decided request must not even be authorized")
		})
	}
}

func TestReconcileFailsClosedWhenClaimsCannotBeRead(t *testing.T) {
	api, double := newKubeAPIDouble(t)
	readErr := errors.New("nodeclaim read unavailable")
	controller := newTestController(t, api, identityProviderFunc(func(context.Context, string, string) (*instance.InstanceIncarnation, error) {
		return liveIncarnation(), nil
	}))
	controller.client = &csrReadClient{claimError: readErr}

	result, err := controller.Reconcile(context.Background(), bootstrapCSR(nodeRequest(t, attestationVM.Name)))
	require.ErrorIs(t, err, readErr)
	require.Zero(t, result, "the failure is retried with the request's own backoff, not a fixed requeue")
	require.Empty(t, double.recordedApprovals())
}

// TestReconcileRetriesTemporaryFailureWithOwnBackoff keeps a request whose live VM
// lookup fails on the rate-limited retry path, not on the fixed recheck interval,
// and leaves every other request unaffected.
func TestReconcileRetriesTemporaryFailureWithOwnBackoff(t *testing.T) {
	failing := legacyCSR(legacyRequestPEM(t, nil))
	failing.Name = "csr-failing"
	nodeName := "karpenter-other"
	other := registeredNodeClaim("other", nodeName, 42)
	selfRenewal := nodeCSR(nodeRequest(t, nodeName), nodeName)
	selfRenewal.Name = "csr-renewal"

	api, double := newKubeAPIDouble(t)
	double.sarAllowed = true
	controller := newTestController(t, api, identityProviderFunc(func(context.Context, string, string) (*instance.InstanceIncarnation, error) {
		return nil, errors.New("compute unavailable")
	}))
	controller.client = &csrReadClient{claims: []karpv1.NodeClaim{launchedLegacyClaim(), other}}

	result, err := controller.Reconcile(context.Background(), failing)
	require.Error(t, err, "the temporary identity failure is reported for retry")
	require.True(t, isRetryable(err))
	require.Zero(t, result)

	result, err = controller.Reconcile(context.Background(), selfRenewal)
	require.NoError(t, err)
	require.Zero(t, result)
	approvals := double.recordedApprovals()
	require.Len(t, approvals, 1, "the unrelated request must still be approved")
	require.Equal(t, "csr-renewal", approvals[0].Name)
}

func TestReconcileSkipsUnrelatedRequestsBeforeReadingClaims(t *testing.T) {
	decided := kubeletCSR([]byte("unused"), bootstrapUser)
	decided.Status.Certificate = []byte("already issued")
	otherSigner := kubeletCSR([]byte("unused"), bootstrapUser)
	otherSigner.Spec.SignerName = certv1.KubeletServingSignerName
	unknownUser := kubeletCSR([]byte("unused"), "unrelated-requester")
	api, double := newKubeAPIDouble(t)
	controller := newTestController(t, api, identityProviderFunc(func(context.Context, string, string) (*instance.InstanceIncarnation, error) {
		t.Fatal("irrelevant requests must not read VM identity")
		return nil, nil
	}))
	controller.client = &csrReadClient{claimError: errors.New("NodeClaims must not be read for these requests")}
	for _, request := range []*certv1.CertificateSigningRequest{decided, otherSigner, unknownUser} {
		result, err := controller.Reconcile(context.Background(), request)
		require.NoError(t, err)
		require.Zero(t, result, "a request that is not ours to decide is never queued again")
	}
	require.Empty(t, double.recordedReviews())
	require.Empty(t, double.recordedApprovals())
}

// TestReconcileRechecksOnlyRequestsThatCanStillBecomeEligible keeps a request that
// arrived before its NodeClaim launched on a bounded recheck that slows down as it
// ages and ends with the enrollment window, while a request whose own content rules
// it out, or one that is decided, leaves the queue.
func TestReconcileRechecksOnlyRequestsThatCanStillBecomeEligible(t *testing.T) {
	notLaunched := claimForFixture(t, "pending")
	notLaunched.Status.ProviderID = ""
	malformed := bootstrapCSR([]byte("not a certificate request"))

	api, double := newKubeAPIDouble(t)
	double.sarAllowed = true
	controller := newTestController(t, api, identityProviderFunc(func(context.Context, string, string) (*instance.InstanceIncarnation, error) {
		return liveIncarnation(), nil
	}))
	controller.client = &csrReadClient{claims: []karpv1.NodeClaim{notLaunched}}

	now := time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC)
	controller.now = func() time.Time { return now }
	request := func(age time.Duration) *certv1.CertificateSigningRequest {
		csr := bootstrapCSR(nodeRequest(t, attestationVM.Name))
		csr.CreationTimestamp = metav1.NewTime(now.Add(-age))
		return csr
	}

	for _, tc := range []struct {
		age  time.Duration
		want time.Duration
	}{
		{age: 0, want: csrRecheckMin},
		{age: time.Second, want: csrRecheckMin},
		{age: time.Minute, want: 30 * time.Second},
		{age: 10 * time.Minute, want: 5 * time.Minute},
		{age: csrRecheckWindow - time.Second, want: (csrRecheckWindow - time.Second) / 2},
		{age: csrRecheckWindow, want: 0},
		{age: time.Hour, want: 0},
	} {
		result, err := controller.Reconcile(context.Background(), request(tc.age))
		require.NoError(t, err)
		require.Equal(t, tc.want, result.RequeueAfter, "request age %s", tc.age)
	}

	result, err := controller.Reconcile(context.Background(), bootstrapCSR(nodeRequest(t, attestationVM.Name)))
	require.NoError(t, err)
	require.Equal(t, csrRecheckMin, result.RequeueAfter, "a request without a creation time starts the window")

	result, err = controller.Reconcile(context.Background(), malformed)
	require.NoError(t, err)
	require.Zero(t, result, "a request that can never be valid is not queued again")
	require.Empty(t, double.recordedApprovals())
}

// TestReconcileBoundsEachRequestIndependently gives every request its own deadline
// that is released before the next one starts.
func TestReconcileBoundsEachRequestIndependently(t *testing.T) {
	first := legacyCSR(legacyRequestPEM(t, nil))
	second := first.DeepCopy()
	second.Name = "csr-next"
	api, double := newKubeAPIDouble(t)
	double.sarAllowed = true
	var firstContext context.Context
	provider := identityProviderFunc(func(ctx context.Context, _, _ string) (*instance.InstanceIncarnation, error) {
		deadline, ok := ctx.Deadline()
		require.True(t, ok, "each authorization attempt needs an end-to-end deadline")
		require.LessOrEqual(t, time.Until(deadline), 30*time.Second)
		require.NoError(t, ctx.Err())
		if firstContext == nil {
			firstContext = ctx
			return nil, context.DeadlineExceeded
		}
		require.ErrorIs(t, firstContext.Err(), context.Canceled, "release the first request's scope before the next")
		return liveIncarnation(), nil
	})
	controller := NewController(api, provider, disabledPolicy())
	controller.client = &csrReadClient{claims: []karpv1.NodeClaim{launchedLegacyClaim()}}
	_, err := controller.Reconcile(context.Background(), first)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	_, err = controller.Reconcile(context.Background(), second)
	require.NoError(t, err)
	approvals := double.recordedApprovals()
	require.Len(t, approvals, 1)
	require.Equal(t, second.Name, approvals[0].Name)
	require.Len(t, double.recordedReviews(), 1, "a timed-out authorization must not reach SAR or approval")
}

func TestReconcileReportsApprovalConflict(t *testing.T) {
	api, double := newKubeAPIDouble(t)
	double.sarAllowed = true
	double.approvalConflict = true
	controller := newTestController(t, api, identityProviderFunc(func(context.Context, string, string) (*instance.InstanceIncarnation, error) {
		return liveIncarnation(), nil
	}))
	controller.client = &csrReadClient{claims: []karpv1.NodeClaim{claimForFixture(t, "pending")}}

	result, err := controller.Reconcile(context.Background(), bootstrapCSR(nodeRequest(t, attestationVM.Name)))
	require.Error(t, err, "a lost approval race is reported and retried against the reloaded request")
	require.Zero(t, result)
	require.Empty(t, double.recordedApprovals())
}

// csrReadClient serves the NodeClaim reads and records the NodeClaim patches of
// the controller under test.
type csrReadClient struct {
	client.Client
	claims     []karpv1.NodeClaim
	claimError error
	patched    []*karpv1.NodeClaim
	patchError error
}

func (c *csrReadClient) Patch(_ context.Context, obj client.Object, _ client.Patch, _ ...client.PatchOption) error {
	if c.patchError != nil {
		return c.patchError
	}
	c.patched = append(c.patched, obj.(*karpv1.NodeClaim).DeepCopy())
	return nil
}

func (c *csrReadClient) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	objects, ok := list.(*karpv1.NodeClaimList)
	if !ok {
		return fmt.Errorf("unexpected list type %T", list)
	}
	if c.claimError != nil {
		return c.claimError
	}
	objects.Items = c.claims
	return nil
}

// kubeAPIDouble serves the CSR approval and SubjectAccessReview endpoints the
// controller calls and records what it received.
type kubeAPIDouble struct {
	mu               sync.Mutex
	reviews          []authorizationv1.SubjectAccessReview
	approvals        []certv1.CertificateSigningRequest
	sarAllowed       bool
	sarFailure       bool
	approvalConflict bool
}

func (d *kubeAPIDouble) recordedReviews() []authorizationv1.SubjectAccessReview {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]authorizationv1.SubjectAccessReview(nil), d.reviews...)
}

func (d *kubeAPIDouble) recordedApprovals() []certv1.CertificateSigningRequest {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]certv1.CertificateSigningRequest(nil), d.approvals...)
}

func newKubeAPIDouble(t *testing.T) (kubernetes.Interface, *kubeAPIDouble) {
	t.Helper()
	double := &kubeAPIDouble{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/apis/authorization.k8s.io/v1/subjectaccessreviews":
			if double.sarFailure {
				http.Error(w, "subject access review unavailable", http.StatusInternalServerError)
				return
			}
			var review authorizationv1.SubjectAccessReview
			if err := json.NewDecoder(r.Body).Decode(&review); err != nil {
				t.Errorf("decoding subject access review: %v", err)
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
			double.mu.Lock()
			double.reviews = append(double.reviews, review)
			double.mu.Unlock()
			review.Status.Allowed = double.sarAllowed
			writeJSON(t, w, &review)
		case r.Method == http.MethodPut && r.URL.Path == "/apis/certificates.k8s.io/v1/certificatesigningrequests/csr-test/approval",
			r.Method == http.MethodPut && len(r.URL.Path) > len("/approval") && r.URL.Path[len(r.URL.Path)-len("/approval"):] == "/approval":
			if double.approvalConflict {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","message":"the object has been modified","reason":"Conflict","code":409}`))
				return
			}
			var request certv1.CertificateSigningRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decoding approval: %v", err)
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
			double.mu.Lock()
			double.approvals = append(double.approvals, request)
			double.mu.Unlock()
			writeJSON(t, w, &request)
		default:
			t.Errorf("unexpected Kubernetes request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	api, err := kubernetes.NewForConfig(&rest.Config{
		Host:          server.URL,
		ContentConfig: rest.ContentConfig{ContentType: "application/json"},
	})
	require.NoError(t, err)
	return api, double
}

func writeJSON(t *testing.T, w http.ResponseWriter, value any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(value); err != nil {
		t.Errorf("encoding response: %v", err)
	}
}

func TestReconcileRecordsEnrollmentOnlyForApprovedBootstrap(t *testing.T) {
	const nodeName = "karpenter-target"
	enrolledAt := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	identity := identityProviderFunc(func(context.Context, string, string) (*instance.InstanceIncarnation, error) {
		return liveIncarnation(), nil
	})
	registeredFixtureClaim := registeredNodeClaim("registered", attestationVM.Name, attestationVM.ID)

	for _, tt := range []struct {
		name   string
		csr    func(*testing.T) *certv1.CertificateSigningRequest
		claims []karpv1.NodeClaim
		record bool
	}{
		{
			name: "bootstrap of a launched claim",
			csr: func(t *testing.T) *certv1.CertificateSigningRequest {
				return bootstrapCSR(nodeRequest(t, attestationVM.Name))
			},
			claims: []karpv1.NodeClaim{claimForFixture(t, "pending")},
			record: true,
		},
		{
			name: "bootstrap request for a registered claim",
			csr: func(t *testing.T) *certv1.CertificateSigningRequest {
				return bootstrapCSR(nodeRequest(t, attestationVM.Name))
			},
			claims: []karpv1.NodeClaim{registeredFixtureClaim},
		},
		{
			name: "renewal of a registered node",
			csr: func(t *testing.T) *certv1.CertificateSigningRequest {
				return nodeCSR(nodeRequest(t, nodeName), nodeName)
			},
			claims: []karpv1.NodeClaim{registeredNodeClaim("target", nodeName, 42)},
		},
		{
			name: "request that is not authorized",
			csr: func(t *testing.T) *certv1.CertificateSigningRequest {
				return kubeletCSR(nodeRequest(t, attestationVM.Name), "system:serviceaccount:default:csr-creator", nodePoolOrg)
			},
			claims: []karpv1.NodeClaim{claimForFixture(t, "pending")},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			api, double := newKubeAPIDouble(t)
			double.sarAllowed = true
			controller := newTestController(t, api, identity)
			controller.now = func() time.Time { return enrolledAt }
			reads := &csrReadClient{claims: tt.claims}
			controller.client = reads

			_, err := controller.Reconcile(context.Background(), tt.csr(t))
			require.NoError(t, err)

			if !tt.record {
				require.Empty(t, reads.patched)
				return
			}
			require.Len(t, double.recordedApprovals(), 1)
			require.Len(t, reads.patched, 1)
			require.Equal(t, "pending", reads.patched[0].Name)
			require.Equal(t, "2026-11-24T12:00:00Z", reads.patched[0].Annotations[v1alpha1.AnnotationKubeletEnrolledAt])
		})
	}
}

func TestReconcileRecordsNoEnrollmentWhenApprovalFails(t *testing.T) {
	api, double := newKubeAPIDouble(t)
	double.sarAllowed = true
	double.approvalConflict = true
	controller := newTestController(t, api, identityProviderFunc(func(context.Context, string, string) (*instance.InstanceIncarnation, error) {
		return liveIncarnation(), nil
	}))
	reads := &csrReadClient{claims: []karpv1.NodeClaim{claimForFixture(t, "pending")}}
	controller.client = reads

	_, err := controller.Reconcile(context.Background(), bootstrapCSR(nodeRequest(t, attestationVM.Name)))
	require.Error(t, err)
	require.Empty(t, reads.patched, "a claim must not look enrolled while its certificate request is unapproved")
}

func TestReconcileRetriesMissedEnrollmentOnlyForOwnApprovals(t *testing.T) {
	approved := func(reason string) *certv1.CertificateSigningRequest {
		request := bootstrapCSR(nodeRequest(t, attestationVM.Name))
		request.Status.Conditions = []certv1.CertificateSigningRequestCondition{{Type: certv1.CertificateApproved, Status: "True", Reason: reason}}
		return request
	}
	annotated := claimForFixture(t, "pending")
	annotated.Annotations[v1alpha1.AnnotationKubeletEnrolledAt] = "2026-11-24T11:00:00Z"

	for _, tt := range []struct {
		name   string
		csr    *certv1.CertificateSigningRequest
		claim  karpv1.NodeClaim
		record bool
	}{
		{name: "own approval whose annotation write failed", csr: approved("KarpenterAutoApprover"), claim: claimForFixture(t, "pending"), record: true},
		{name: "approval by another approver", csr: approved("SomeoneElse"), claim: claimForFixture(t, "pending")},
		{name: "claim that has registered since", csr: approved("KarpenterAutoApprover"), claim: registeredNodeClaim("pending", attestationVM.Name, attestationVM.ID)},
		{name: "annotation already written", csr: approved("KarpenterAutoApprover"), claim: annotated},
	} {
		t.Run(tt.name, func(t *testing.T) {
			api, double := newKubeAPIDouble(t)
			double.sarAllowed = true
			controller := newTestController(t, api, identityProviderFunc(func(context.Context, string, string) (*instance.InstanceIncarnation, error) {
				t.Error("a decided request must not be attested again")
				return nil, errors.New("unexpected identity lookup")
			}))
			reads := &csrReadClient{claims: []karpv1.NodeClaim{tt.claim}}
			controller.client = reads

			_, err := controller.Reconcile(context.Background(), tt.csr)
			require.NoError(t, err)
			require.Empty(t, double.recordedApprovals(), "the approval loop must not reapprove a decided request")
			if tt.record {
				require.Len(t, reads.patched, 1)
				require.Contains(t, reads.patched[0].Annotations, v1alpha1.AnnotationKubeletEnrolledAt)
			} else {
				require.Empty(t, reads.patched)
			}
		})
	}
}

// TestReconcileReportsFailedEnrollmentRecord keeps a failed annotation write on the
// request's own retry, both right after the approval and for the already approved
// request that the retry reads back.
func TestReconcileReportsFailedEnrollmentRecord(t *testing.T) {
	identity := identityProviderFunc(func(context.Context, string, string) (*instance.InstanceIncarnation, error) {
		return liveIncarnation(), nil
	})
	patchErr := errors.New("nodeclaim patch conflict")

	api, double := newKubeAPIDouble(t)
	double.sarAllowed = true
	controller := newTestController(t, api, identity)
	controller.client = &csrReadClient{claims: []karpv1.NodeClaim{claimForFixture(t, "pending")}, patchError: patchErr}

	request := bootstrapCSR(nodeRequest(t, attestationVM.Name))
	result, err := controller.Reconcile(context.Background(), request)
	require.ErrorIs(t, err, patchErr)
	require.Zero(t, result)
	require.Len(t, double.recordedApprovals(), 1, "the approval stands; only the record is retried")

	// The retry sees the request this controller approved and must not reapprove it.
	approved := request.DeepCopy()
	approved.Status.Conditions = []certv1.CertificateSigningRequestCondition{{Type: certv1.CertificateApproved, Status: "True", Reason: autoApproverReason}}
	_, err = controller.Reconcile(context.Background(), approved)
	require.ErrorIs(t, err, patchErr)
	require.Len(t, double.recordedApprovals(), 1)
}
