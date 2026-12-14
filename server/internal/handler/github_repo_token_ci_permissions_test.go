package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

// fakeGitHubInstallations stubs the App endpoints used when minting repository
// tokens: GET /app/installations/{id} reports granted, and POST
// .../access_tokens records each requested permission set. refuse decides
// whether GitHub rejects a requested set as ungranted.
type fakeGitHubInstallations struct {
	granted   map[string]string
	lookup    int // status for the installation lookup; 0 means 200
	refuse    func(perms map[string]string) bool
	requested []map[string]string
	repos     [][]string
}

func (f *fakeGitHubInstallations) start(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			if f.lookup != 0 {
				w.WriteHeader(f.lookup)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"permissions": f.granted})
			return
		}
		var req struct {
			Repositories []string          `json:"repositories"`
			Permissions  map[string]string `json:"permissions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.requested = append(f.requested, req.Permissions)
		f.repos = append(f.repos, req.Repositories)
		if f.refuse != nil && f.refuse(req.Permissions) {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "The permissions requested are not granted to this installation."})
			return
		}
		confirmed := make([]map[string]any, 0, len(req.Repositories))
		for _, name := range req.Repositories {
			confirmed = append(confirmed, map[string]any{"name": name, "owner": map[string]any{"login": "multica-ai"}})
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"token": "ghs_token", "repositories": confirmed})
	}))
	t.Cleanup(srv.Close)
	prevBase := githubAPIBase
	githubAPIBase = srv.URL
	t.Cleanup(func() { githubAPIBase = prevBase })
}

func mintMultiRepo(t *testing.T) (string, error) {
	t.Helper()
	return createRepositoriesInstallationToken(context.Background(), "jwt", 101, "multica-ai", []string{"multica", "multica-cloud"})
}

// When the installation grants Actions, Checks and Commit statuses read, the
// managed token carries them so agents can read CI runs, logs and checks
// (#12683). Each optional permission is decided on its own.
func TestCreateRepositoriesInstallationToken_AddsGrantedCIReadPermissions(t *testing.T) {
	cases := []struct {
		name    string
		granted map[string]string
		want    map[string]string
	}{
		{
			name:    "all optional permissions granted",
			granted: map[string]string{"contents": "write", "pull_requests": "write", "metadata": "read", "issues": "write", "actions": "read", "checks": "read", "statuses": "read"},
			want:    map[string]string{"contents": "write", "pull_requests": "write", "metadata": "read", "issues": "write", "actions": "read", "checks": "read", "statuses": "read"},
		},
		{
			name:    "CI reads granted without issues write",
			granted: map[string]string{"contents": "write", "pull_requests": "write", "metadata": "read", "actions": "write", "checks": "read"},
			want:    map[string]string{"contents": "write", "pull_requests": "write", "metadata": "read", "actions": "read", "checks": "read"},
		},
		{
			name:    "issues write granted without CI reads",
			granted: map[string]string{"contents": "write", "pull_requests": "write", "metadata": "read", "issues": "write"},
			want:    map[string]string{"contents": "write", "pull_requests": "write", "metadata": "read", "issues": "write"},
		},
		{
			name:    "issues read does not satisfy issues write",
			granted: map[string]string{"contents": "write", "pull_requests": "write", "metadata": "read", "issues": "read", "statuses": "read"},
			want:    map[string]string{"contents": "write", "pull_requests": "write", "metadata": "read", "statuses": "read"},
		},
		{
			name:    "nothing optional granted",
			granted: map[string]string{"contents": "write", "pull_requests": "write", "metadata": "read"},
			want:    map[string]string{"contents": "write", "pull_requests": "write", "metadata": "read"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeGitHubInstallations{granted: tc.granted}
			f.start(t)
			tok, err := mintMultiRepo(t)
			if err != nil || tok != "ghs_token" {
				t.Fatalf("createRepositoriesInstallationToken = (%q, %v)", tok, err)
			}
			if len(f.requested) != 1 {
				t.Fatalf("expected one token request, got %v", f.requested)
			}
			if !reflect.DeepEqual(f.requested[0], tc.want) {
				t.Fatalf("requested permissions: got %v want %v", f.requested[0], tc.want)
			}
		})
	}
}

// The single-repository mint path uses the same granted-permission selection.
func TestCreateRepositoryInstallationToken_AddsGrantedCIReadPermissions(t *testing.T) {
	f := &fakeGitHubInstallations{granted: map[string]string{"issues": "write", "actions": "read", "checks": "read", "statuses": "read"}}
	f.start(t)
	tok, err := createRepositoryInstallationToken(context.Background(), "jwt", 101, "multica-ai", "multica")
	if err != nil || tok != "ghs_token" {
		t.Fatalf("createRepositoryInstallationToken = (%q, %v)", tok, err)
	}
	want := map[string]string{"contents": "write", "pull_requests": "write", "metadata": "read", "issues": "write", "actions": "read", "checks": "read", "statuses": "read"}
	if len(f.requested) != 1 || !reflect.DeepEqual(f.requested[0], want) {
		t.Fatalf("requested permissions: got %v want %v", f.requested, want)
	}
}

// If GitHub refuses the selected set as ungranted anyway (for example the
// installation's permissions changed after the lookup), minting retries once
// with the core set instead of failing.
func TestCreateRepositoriesInstallationToken_RetriesCoreWhenGrantedSetRefused(t *testing.T) {
	f := &fakeGitHubInstallations{
		granted: map[string]string{"issues": "write", "actions": "read"},
		refuse:  func(perms map[string]string) bool { return len(perms) > 3 },
	}
	f.start(t)
	tok, err := mintMultiRepo(t)
	if err != nil || tok != "ghs_token" {
		t.Fatalf("createRepositoriesInstallationToken = (%q, %v)", tok, err)
	}
	core := map[string]string{"contents": "write", "pull_requests": "write", "metadata": "read"}
	if len(f.requested) != 2 || !reflect.DeepEqual(f.requested[1], core) {
		t.Fatalf("expected selected set then core retry, got %v", f.requested)
	}
}

// A refusal of the core set itself still surfaces as a permissions gap.
func TestCreateRepositoriesInstallationToken_CoreRefusalIsPermissionError(t *testing.T) {
	f := &fakeGitHubInstallations{
		granted: map[string]string{"actions": "read"},
		refuse:  func(perms map[string]string) bool { return true },
	}
	f.start(t)
	if _, err := mintMultiRepo(t); !errors.Is(err, errGitHubAppPermissionsNotGranted) {
		t.Fatalf("err = %v, want errGitHubAppPermissionsNotGranted", err)
	}
	if len(f.requested) != 2 {
		t.Fatalf("expected selected set then core retry, got %v", f.requested)
	}
}
