package github

import (
	"maps"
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
		accepted  map[string]any
		requested map[string]string
		want      bool
	}{
		{
			name:      "same permissions",
			accepted:  map[string]any{"metadata": "read", "pull_requests": "read"},
			requested: map[string]string{"metadata": "read", "pull_requests": "read"},
			want:      false,
		},
		{
			name:      "new permission requested",
			accepted:  map[string]any{"metadata": "read"},
			requested: map[string]string{"metadata": "read", "actions": "read"},
			want:      true,
		},
		{
			name:      "access level raised",
			accepted:  map[string]any{"contents": "read"},
			requested: map[string]string{"contents": "write"},
			want:      true,
		},
		{
			name:      "permission dropped",
			accepted:  map[string]any{"metadata": "read", "checks": "read"},
			requested: map[string]string{"metadata": "read"},
			want:      true,
		},
		{
			name:      "nothing accepted yet",
			accepted:  map[string]any{},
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
