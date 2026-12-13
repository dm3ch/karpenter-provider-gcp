/*
Copyright 2025 The CloudPilot AI Authors.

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

package nodepooltemplate

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/api/compute/v1"
	"google.golang.org/api/container/v1"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

func buildContainerService(t *testing.T, srv *httptest.Server) *container.Service {
	t.Helper()
	svc, err := container.NewService(context.Background(),
		option.WithEndpoint(srv.URL+"/"),
		option.WithoutAuthentication(),
	)
	require.NoError(t, err)
	return svc
}

func buildComputeService(t *testing.T, srv *httptest.Server) *compute.Service {
	t.Helper()
	svc, err := compute.NewService(context.Background(),
		option.WithEndpoint(srv.URL+"/"),
		option.WithoutAuthentication(),
	)
	require.NoError(t, err)
	return svc
}

func nodePoolsHandler(pools []*container.NodePool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(&container.ListNodePoolsResponse{NodePools: pools})
	}
}

func singlePoolHandler(p *container.NodePool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(p)
	}
}

func newProvider(t *testing.T, srv *httptest.Server, preferred string) *DefaultProvider {
	t.Helper()
	return &DefaultProvider{
		containerService:  buildContainerService(t, srv),
		preferredPoolName: preferred,
		ClusterInfo:       ClusterInfo{ProjectID: "proj", NodeLocation: "us-central1", Name: "cluster"},
	}
}

func pool(name, status string) *container.NodePool {
	return &container.NodePool{Name: name, Status: status}
}

// --- discoverSourcePool ---

func TestDiscoverSourcePool(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		pools     []*container.NodePool // nil → use singlePoolHandler with preferred
		preferred string
		want      string
		wantErr   string
	}{
		{
			name:      "preferred pool returned directly",
			preferred: "pinned-pool",
			want:      "pinned-pool",
		},
		{
			name:      "preferred pool not running",
			preferred: "pinned-pool",
			wantErr:   "must be RUNNING or RUNNING_WITH_ERROR",
		},
		{
			name:  "default-pool preferred over alphabetical first",
			pools: []*container.NodePool{pool("other-pool", "RUNNING"), pool("default-pool", "RUNNING"), pool("alpha-pool", "RUNNING")},
			want:  "default-pool",
		},
		{
			name:  "first alphabetically when no default-pool",
			pools: []*container.NodePool{pool("zoo-pool", "RUNNING"), pool("alpha-pool", "RUNNING"), pool("mid-pool", "RUNNING")},
			want:  "alpha-pool",
		},
		{
			name:  "skips non-running pools",
			pools: []*container.NodePool{pool("zzz-pool", "PROVISIONING"), pool("default-pool", "RECONCILING"), pool("good-pool", "RUNNING")},
			want:  "good-pool",
		},
		{
			name:  "RUNNING_WITH_ERROR is eligible",
			pools: []*container.NodePool{pool("default-pool", "RUNNING_WITH_ERROR")},
			want:  "default-pool",
		},
		{
			name:    "no pools returns error",
			pools:   nil,
			wantErr: "no eligible",
		},
		{
			name:    "all non-running returns error",
			pools:   []*container.NodePool{pool("default-pool", "PROVISIONING"), pool("other-pool", "RECONCILING")},
			wantErr: "",
		},
		{
			name:  "karpenter-prefixed pool eligible",
			pools: []*container.NodePool{pool("karpenter-workload", "RUNNING")},
			want:  "karpenter-workload",
		},
		{
			name: "karpenter-fallback sorted after user pools",
			pools: []*container.NodePool{
				pool(KarpenterFallbackNodePoolTemplate, "RUNNING"),
				pool("zoo-pool", "RUNNING"),
				pool("alpha-pool", "RUNNING"),
			},
			want: "alpha-pool",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var srv *httptest.Server
			if tc.preferred != "" {
				status := "RUNNING"
				if tc.wantErr != "" {
					status = "PROVISIONING"
				}
				srv = httptest.NewServer(singlePoolHandler(pool(tc.preferred, status)))
			} else {
				srv = httptest.NewServer(nodePoolsHandler(tc.pools))
			}
			defer srv.Close()

			p := newProvider(t, srv, tc.preferred)
			got, err := p.discoverSourcePool(context.Background())
			if tc.wantErr != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.wantErr)
				return
			}
			if tc.want == "" {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestIsPoolEligible(t *testing.T) {
	for _, s := range []string{"RUNNING", "RUNNING_WITH_ERROR"} {
		require.True(t, isPoolEligible(s), "expected %q eligible", s)
	}
	for _, s := range []string{"PROVISIONING", "RECONCILING", "STOPPING", "ERROR", "STATUS_UNSPECIFIED", ""} {
		require.False(t, isPoolEligible(s), "expected %q ineligible", s)
	}
}

func TestGetSourcePoolNameInternal(t *testing.T) {
	t.Run("before discovery", func(t *testing.T) {
		_, err := (&DefaultProvider{}).getSourcePoolName(context.Background())
		require.ErrorContains(t, err, "not yet discovered")
	})
	t.Run("after discovery", func(t *testing.T) {
		name, err := (&DefaultProvider{sourcePoolName: "default-pool"}).getSourcePoolName(context.Background())
		require.NoError(t, err)
		require.Equal(t, "default-pool", name)
	})
}

// --- ensureKarpenterNodePoolTemplate ---

// ensureSrv builds a test server for ensureKarpenterNodePoolTemplate tests.
// clusterStatus/createStatus of 0 means HTTP 200. captured receives the decoded request.
func ensureSrv(t *testing.T, clusterResp *container.Cluster, clusterStatus, createStatus int, captured **container.CreateNodePoolRequest) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(path, "/nodePools/"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"message":"not found","status":"NOT_FOUND"}}`))
		case strings.HasSuffix(path, "/nodePools") && r.Method == http.MethodPost:
			if captured != nil {
				var req container.CreateNodePoolRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				*captured = &req
			}
			if createStatus != 0 && createStatus != http.StatusOK {
				w.WriteHeader(createStatus)
				_, _ = w.Write([]byte(`{"error":{"code":403,"message":"permission denied","status":"PERMISSION_DENIED"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(&container.Operation{Status: "RUNNING", Name: "op-1"})
		default:
			if clusterStatus != 0 && clusterStatus != http.StatusOK {
				w.WriteHeader(clusterStatus)
				_, _ = w.Write([]byte(`{"error":{"code":500,"message":"internal error","status":"INTERNAL"}}`))
				return
			}
			c := clusterResp
			if c == nil {
				c = &container.Cluster{}
			}
			_ = json.NewEncoder(w).Encode(c)
		}
	}))
}

func TestEnsureKarpenterNodePoolTemplate_AlwaysSetFields(t *testing.T) {
	var captured *container.CreateNodePoolRequest
	srv := ensureSrv(t, nil, 0, 0, &captured)
	defer srv.Close()

	require.NoError(t, newProvider(t, srv, "").ensureKarpenterNodePoolTemplate(context.Background(), "sa@proj.iam.gserviceaccount.com"))
	require.NotNil(t, captured)

	cfg := captured.NodePool.Config
	require.True(t, cfg.ShieldedInstanceConfig.EnableSecureBoot)
	require.True(t, cfg.ShieldedInstanceConfig.EnableIntegrityMonitoring)
	require.False(t, cfg.KubeletConfig.InsecureKubeletReadonlyPortEnabled)
	require.Equal(t, "true", cfg.Metadata["block-project-ssh-keys"])
	require.Nil(t, cfg.WorkloadMetadataConfig, "no WI when cluster has none")
	require.Nil(t, captured.NodePool.NetworkConfig, "no NetworkConfig for non-private cluster")
}

func TestEnsureKarpenterNodePoolTemplate_PrivateNodes(t *testing.T) {
	cases := []struct {
		name    string
		cluster *container.Cluster
	}{
		{"DefaultEnablePrivateNodes", &container.Cluster{NetworkConfig: &container.NetworkConfig{DefaultEnablePrivateNodes: true}}},
		{"PrivateClusterConfig", &container.Cluster{PrivateClusterConfig: &container.PrivateClusterConfig{EnablePrivateNodes: true}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var captured *container.CreateNodePoolRequest
			srv := ensureSrv(t, tc.cluster, 0, 0, &captured)
			defer srv.Close()
			require.NoError(t, newProvider(t, srv, "").ensureKarpenterNodePoolTemplate(context.Background(), "sa@proj.iam.gserviceaccount.com"))
			require.NotNil(t, captured.NodePool.NetworkConfig)
			require.True(t, captured.NodePool.NetworkConfig.EnablePrivateNodes)
		})
	}
}

func TestEnsureKarpenterNodePoolTemplate_WorkloadIdentity(t *testing.T) {
	cluster := &container.Cluster{WorkloadIdentityConfig: &container.WorkloadIdentityConfig{WorkloadPool: "proj.svc.id.goog"}}
	var captured *container.CreateNodePoolRequest
	srv := ensureSrv(t, cluster, 0, 0, &captured)
	defer srv.Close()

	require.NoError(t, newProvider(t, srv, "").ensureKarpenterNodePoolTemplate(context.Background(), "sa@proj.iam.gserviceaccount.com"))
	require.Equal(t, "GKE_METADATA", captured.NodePool.Config.WorkloadMetadataConfig.Mode)
}

func TestEnsureKarpenterNodePoolTemplate_ClusterFetchFails_ProceedsWithDefaults(t *testing.T) {
	var captured *container.CreateNodePoolRequest
	srv := ensureSrv(t, nil, http.StatusInternalServerError, 0, &captured)
	defer srv.Close()

	require.NoError(t, newProvider(t, srv, "").ensureKarpenterNodePoolTemplate(context.Background(), "sa@proj.iam.gserviceaccount.com"),
		"cluster fetch failure should not abort fallback creation")
	require.NotNil(t, captured.NodePool.Config.KubeletConfig)
	require.Equal(t, "true", captured.NodePool.Config.Metadata["block-project-ssh-keys"])
	require.Nil(t, captured.NodePool.NetworkConfig, "no conditional fields when cluster config unavailable")
	require.Nil(t, captured.NodePool.Config.WorkloadMetadataConfig)
}

func TestEnsureKarpenterNodePoolTemplate_CreateError_IncludesSAName(t *testing.T) {
	srv := ensureSrv(t, nil, 0, http.StatusForbidden, nil)
	defer srv.Close()

	err := newProvider(t, srv, "").ensureKarpenterNodePoolTemplate(context.Background(), "bad-sa@developer.gserviceaccount.com")
	require.ErrorContains(t, err, "bad-sa@developer.gserviceaccount.com")
}

func TestSyncStatus(t *testing.T) {
	var status atomic.Value
	status.Store("RUNNING")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status.Load() == "503" {
			http.Error(w, `{"error":{"code":503,"message":"backend unavailable"}}`, http.StatusServiceUnavailable)
			return
		}
		singlePoolHandler(pool("bootstrap", status.Load().(string)))(w, r)
	}))
	defer srv.Close()
	ctx := context.Background()

	t.Run("reports nothing before the first discovery", func(t *testing.T) {
		synced, err := newProvider(t, srv, "bootstrap").SyncStatus(ctx)
		require.False(t, synced)
		require.NoError(t, err)
	})

	t.Run("an API error without a cached pool blocks", func(t *testing.T) {
		status.Store("503")
		p := newProvider(t, srv, "bootstrap")
		require.Error(t, p.Sync(ctx))
		synced, err := p.SyncStatus(ctx)
		require.True(t, synced)
		require.ErrorContains(t, err, "backend unavailable")
	})

	t.Run("discovery outcomes with a cached pool", func(t *testing.T) {
		status.Store("RUNNING")
		p := newProvider(t, srv, "bootstrap")
		require.NoError(t, p.Sync(ctx))
		synced, err := p.SyncStatus(ctx)
		require.True(t, synced)
		require.NoError(t, err)

		status.Store("503")
		require.Error(t, p.Sync(ctx))
		p.ClusterInfo.Name = ""
		require.Error(t, p.EnsureFallbackPool(ctx))
		_, err = p.SyncStatus(ctx)
		require.NoError(t, err, "a transient API error and a fallback failure are not reported while the cached pool is usable")

		status.Store("ERROR")
		require.Error(t, p.Sync(ctx))
		status.Store("503")
		for range 3 {
			require.Error(t, p.Sync(ctx))
			require.Error(t, p.EnsureFallbackPool(ctx))
		}
		_, err = p.SyncStatus(ctx)
		require.EqualError(t, err, `clusterName is required but was empty; preferred pool "bootstrap" has status "ERROR" (must be RUNNING or RUNNING_WITH_ERROR)`,
			"repeated cycles must not grow the message or replace a recorded pool failure with a transient one")

		status.Store("RUNNING")
		require.NoError(t, p.Sync(ctx))
		_, err = p.SyncStatus(ctx)
		require.NoError(t, err, "a successful discovery clears the previous error")
	})
}

func TestIsTransientAPIError(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"rate limited":  {err: &googleapi.Error{Code: http.StatusTooManyRequests}, want: true},
		"network error": {err: &net.OpError{Op: "dial", Err: errors.New("connection refused")}, want: true},
		"not found":     {err: &googleapi.Error{Code: http.StatusNotFound}, want: false},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, isTransientAPIError(tc.err))
		})
	}
}
