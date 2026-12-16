package github

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/go-github/v92/github"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
)

func Test_hashRepositoryName(t *testing.T) {
	t.Parallel()

	if hashRepositoryName("Hello-World") != hashRepositoryName("hello-world") {
		t.Fatalf("expected %q and %q to hash equal", "Hello-World", "hello-world")
	}

	if hashRepositoryName("repo-a") == hashRepositoryName("repo-b") {
		t.Fatalf("expected %q and %q to hash differently", "repo-a", "repo-b")
	}
}

func Test_selectedRepositoriesSetIgnoresCase(t *testing.T) {
	t.Parallel()

	a := schema.NewSet(hashRepositoryName, []any{"Repo-A", "repo-b"})
	b := schema.NewSet(hashRepositoryName, []any{"repo-a", "REPO-B"})

	if got := a.Difference(b).Len(); got != 0 {
		t.Fatalf("expected a.Difference(b) to be empty, got %d elements", got)
	}
	if got := b.Difference(a).Len(); got != 0 {
		t.Fatalf("expected b.Difference(a) to be empty, got %d elements", got)
	}

	c := schema.NewSet(hashRepositoryName, []any{"repo-a", "repo-c"})

	diff := c.Difference(a).List()
	if len(diff) != 1 || diff[0] != "repo-c" {
		t.Fatalf("expected c.Difference(a) to be [\"repo-c\"], got %v", diff)
	}
	if got := a.Difference(c).Len(); got != 1 {
		t.Fatalf("expected a.Difference(c) to have 1 element, got %d", got)
	}
}

func Test_permissionsDrifted(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		accepted  map[string]string
		requested map[string]string
		want      bool
	}{
		{
			name:      "same permissions",
			accepted:  map[string]string{"metadata": "read", "pull_requests": "read"},
			requested: map[string]string{"metadata": "read", "pull_requests": "read"},
			want:      false,
		},
		{
			name:      "new permission requested",
			accepted:  map[string]string{"metadata": "read"},
			requested: map[string]string{"metadata": "read", "actions": "read"},
			want:      true,
		},
		{
			name:      "access level raised",
			accepted:  map[string]string{"contents": "read"},
			requested: map[string]string{"contents": "write"},
			want:      true,
		},
		{
			name:      "permission dropped",
			accepted:  map[string]string{"metadata": "read", "checks": "read"},
			requested: map[string]string{"metadata": "read"},
			want:      true,
		},
		{
			name:      "nothing accepted yet",
			accepted:  map[string]string{},
			requested: map[string]string{"metadata": "read"},
			want:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := permissionsDrifted(tt.accepted, tt.requested); got != tt.want {
				t.Fatalf("permissionsDrifted(%v, %v) = %t, want %t", tt.accepted, tt.requested, got, tt.want)
			}
		})
	}
}

func Test_installationPermissionsMap(t *testing.T) {
	t.Parallel()

	got, err := installationPermissionsMap(&github.InstallationPermissions{
		Metadata:                         new("read"),
		OrganizationPersonalAccessTokens: new("write"),
		EnterpriseOrganizations:          new("read"),
	})
	if err != nil {
		t.Fatalf("installationPermissionsMap: %v", err)
	}
	want := map[string]string{
		"metadata":                            "read",
		"organization_personal_access_tokens": "write",
		"enterprise_organizations":            "read",
	}
	if !maps.Equal(got, want) {
		t.Fatalf("installationPermissionsMap() = %v, want %v", got, want)
	}

	empty, err := installationPermissionsMap(nil)
	if err != nil || len(empty) != 0 {
		t.Fatalf("installationPermissionsMap(nil) = %v, %v; want empty map", empty, err)
	}
}

// Without a list of account permissions, the ones learned from an earlier accept are what keep an app requesting
// 'emails' from planning a re-install on every run.
func Test_permissionsDriftIgnoresLearnedAccountPermissions(t *testing.T) {
	t.Parallel()

	held := map[string]string{"contents": "write", "metadata": "read"}
	requested := map[string]string{"contents": "write", "emails": "read", "metadata": "read"}

	if !permissionsDrifted(held, installablePermissions(requested, map[string]string{})) {
		t.Fatalf("an account permission not learned yet must plan one re-install")
	}
	if permissionsDrifted(held, installablePermissions(requested, map[string]string{"emails": "read"})) {
		t.Fatalf("a learned account permission must not plan a re-install")
	}

	requested["checks"] = "write"
	if !permissionsDrifted(held, installablePermissions(requested, map[string]string{"emails": "read"})) {
		t.Fatalf("a new installation permission must still plan a re-install")
	}
}

func Test_missingPermissions(t *testing.T) {
	t.Parallel()

	got := missingPermissions(
		map[string]string{"contents": "write", "emails": "read", "followers": "read"},
		map[string]string{"contents": "read"},
	)
	// A lower level means the accept hasn't landed yet, not that users grant it.
	want := map[string]string{"emails": "read", "followers": "read"}
	if !maps.Equal(got, want) {
		t.Fatalf("missingPermissions() = %v, want %v", got, want)
	}
}

func Test_stillAccountPermissions(t *testing.T) {
	t.Parallel()

	got := stillAccountPermissions(
		map[string]string{"emails": "read", "followers": "read", "checks": "write"},
		map[string]string{"emails": "write", "checks": "write", "metadata": "read"},
		map[string]string{"checks": "write", "metadata": "read"},
	)
	want := map[string]string{"emails": "write"}
	if !maps.Equal(got, want) {
		t.Fatalf("stillAccountPermissions() = %v, want %v", got, want)
	}
}

func Test_appRequestedPermissions(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /apps/remote-agent", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"slug":"remote-agent","permissions":{"contents":"write","emails":"read","metadata":"read"}}`))
	})
	mux.HandleFunc("GET /apps/broken-app", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	client := mustCreateTestGitHubClient(t, server.URL+"/", github.WithDisableRateLimitCheck())

	got, err := appRequestedPermissions(t.Context(), client, "remote-agent")
	if err != nil {
		t.Fatalf("appRequestedPermissions: %v", err)
	}
	if want := map[string]string{"contents": "write", "emails": "read", "metadata": "read"}; !maps.Equal(got, want) {
		t.Fatalf("appRequestedPermissions() = %v, want %v", got, want)
	}

	missing, err := appRequestedPermissions(t.Context(), client, "deleted-app")
	if err != nil || missing != nil {
		t.Fatalf("appRequestedPermissions(deleted-app) = %v, %v; want nil, nil", missing, err)
	}

	if _, err := appRequestedPermissions(t.Context(), client, "broken-app"); err == nil {
		t.Fatalf("appRequestedPermissions(broken-app) returned no error")
	}
}
