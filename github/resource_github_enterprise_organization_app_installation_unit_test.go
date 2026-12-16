package github

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-github/v92/github"
	"github.com/hashicorp/go-cty/cty"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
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

	if !permissionsDrifted(held, withoutPermissions(requested, map[string]string{})) {
		t.Fatalf("an account permission not learned yet must plan one re-install")
	}
	if permissionsDrifted(held, withoutPermissions(requested, map[string]string{"emails": "read"})) {
		t.Fatalf("a learned account permission must not plan a re-install")
	}

	requested["checks"] = "write"
	if !permissionsDrifted(held, withoutPermissions(requested, map[string]string{"emails": "read"})) {
		t.Fatalf("a new installation permission must still plan a re-install")
	}
}

func Test_accountPermissions(t *testing.T) {
	t.Parallel()

	requested := map[string]string{"contents": "write", "emails": "write", "checks": "write"}
	held := map[string]string{"contents": "read", "checks": "write"}
	tests := []struct {
		name         string
		learned      map[string]string
		requested    map[string]string
		justAccepted bool
		want         map[string]string
	}{
		{
			name:         "after an accept, only permissions missing altogether are learned",
			requested:    requested,
			justAccepted: true,
			// contents is held at a lower level: the accept hasn't landed, which says nothing about who grants it.
			want: map[string]string{"emails": "write"},
		},
		{
			name:      "refresh keeps learned ones still requested and unheld, at the requested level",
			learned:   map[string]string{"emails": "read", "followers": "read", "checks": "write"},
			requested: requested,
			want:      map[string]string{"emails": "write"},
		},
		{
			name:    "an app that wasn't read keeps what was learned",
			learned: map[string]string{"emails": "read"},
			want:    map[string]string{"emails": "read"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := accountPermissions(tt.learned, tt.requested, held, tt.justAccepted); !maps.Equal(got, tt.want) {
				t.Fatalf("accountPermissions() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_appRequestedPermissions(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /apps/example-app", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"slug":"example-app","permissions":{"contents":"write","emails":"read","metadata":"read"}}`))
	})
	mux.HandleFunc("GET /apps/broken-app", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	client := mustCreateTestGitHubClient(t, server.URL+"/", github.WithDisableRateLimitCheck())

	got, err := appRequestedPermissions(t.Context(), client, "example-app")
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

// fakeEnterpriseInstallation serves one app installed on one organization, and counts re-installs.
type fakeEnterpriseInstallation struct {
	appStatus               int // 0 serves the app
	appPermissions          string
	installationPermissions string
	installs                int
}

func (f *fakeEnterpriseInstallation) owner(t *testing.T) *Owner {
	t.Helper()

	installation := func() string {
		return `{"id":1,"client_id":"Iv1","app_slug":"example-app","repository_selection":"all","events":[],"permissions":` + f.installationPermissions + `}`
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /apps/example-app", func(w http.ResponseWriter, _ *http.Request) {
		if f.appStatus != 0 {
			w.WriteHeader(f.appStatus)
			return
		}
		_, _ = w.Write([]byte(`{"slug":"example-app","permissions":` + f.appPermissions + `}`))
	})
	mux.HandleFunc("GET /enterprises/example-enterprise/apps/organizations/example-org/installations", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[` + installation() + `]`))
	})
	mux.HandleFunc("POST /enterprises/example-enterprise/apps/organizations/example-org/installations", func(w http.ResponseWriter, _ *http.Request) {
		f.installs++
		_, _ = w.Write([]byte(installation()))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	return &Owner{v3client: mustCreateTestGitHubClient(t, server.URL+"/", github.WithDisableRateLimitCheck()), maxPerPage: 100}
}

func installationState(accountPermissions map[string]string) *terraform.InstanceState {
	attributes := map[string]string{
		"id":                           "example-enterprise:example-org:Iv1",
		"enterprise_slug":              "example-enterprise",
		"organization":                 "example-org",
		"client_id":                    "Iv1",
		"repository_selection":         "all",
		"installation_id":              "1",
		"app_slug":                     "example-app",
		"auto_accept_permission_drift": "true",
		"permissions.%":                "2",
		"permissions.contents":         "write",
		"permissions.metadata":         "read",
		"account_permissions.%":        strconv.Itoa(len(accountPermissions)),
	}
	for name, level := range accountPermissions {
		attributes["account_permissions."+name] = level
	}
	return &terraform.InstanceState{ID: "example-enterprise:example-org:Iv1", Attributes: attributes}
}

func installationConfig() *terraform.ResourceConfig {
	return terraform.NewResourceConfigRaw(map[string]any{
		"enterprise_slug":              "example-enterprise",
		"organization":                 "example-org",
		"client_id":                    "Iv1",
		"repository_selection":         "all",
		"auto_accept_permission_drift": true,
	})
}

func plansReinstall(diff *terraform.InstanceDiff) bool {
	if diff == nil {
		return false
	}
	attr, ok := diff.Attributes["permissions.%"]
	return ok && attr.NewComputed
}

func Test_enterpriseOrganizationAppInstallationDrift(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		appPermissions string
		learned        map[string]string
		wantReinstall  bool
	}{
		{
			name:           "learned account permission plans nothing",
			appPermissions: `{"contents":"write","emails":"read","metadata":"read"}`,
			learned:        map[string]string{"emails": "read"},
		},
		{
			name:           "account permission not learned yet plans one re-install",
			appPermissions: `{"contents":"write","emails":"read","metadata":"read"}`,
			wantReinstall:  true,
		},
		{
			name:           "new installation permission plans a re-install",
			appPermissions: `{"checks":"write","contents":"write","emails":"read","metadata":"read"}`,
			learned:        map[string]string{"emails": "read"},
			wantReinstall:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fake := &fakeEnterpriseInstallation{appPermissions: tt.appPermissions, installationPermissions: `{"contents":"write","metadata":"read"}`}

			diff, err := resourceGithubEnterpriseOrganizationAppInstallation().Diff(t.Context(), installationState(tt.learned), installationConfig(), fake.owner(t))
			if err != nil {
				t.Fatalf("Diff: %v", err)
			}
			if got := plansReinstall(diff); got != tt.wantReinstall {
				t.Fatalf("plans re-install = %t, want %t (diff %v)", got, tt.wantReinstall, diff)
			}
		})
	}
}

func Test_enterpriseOrganizationAppInstallationDriftNeedsTheApp(t *testing.T) {
	t.Parallel()
	fake := &fakeEnterpriseInstallation{appStatus: http.StatusNotFound, installationPermissions: `{"contents":"write","metadata":"read"}`}

	_, err := resourceGithubEnterpriseOrganizationAppInstallation().Diff(t.Context(), installationState(nil), installationConfig(), fake.owner(t))
	if err == nil {
		t.Fatalf("Diff returned no error for an app the token can't see")
	}
}

func Test_enterpriseOrganizationAppInstallationReadKeepsLearnedPermissions(t *testing.T) {
	t.Parallel()
	fake := &fakeEnterpriseInstallation{
		appPermissions:          `{"contents":"write","emails":"read","metadata":"read"}`,
		installationPermissions: `{"contents":"write","metadata":"read"}`,
	}
	r := resourceGithubEnterpriseOrganizationAppInstallation()
	d := r.Data(installationState(map[string]string{"emails": "read", "followers": "read"}))

	if diags := resourceGithubEnterpriseOrganizationAppInstallationRead(t.Context(), d, fake.owner(t)); diags.HasError() {
		t.Fatalf("Read: %v", diags)
	}
	if got, want := stringMap(d.Get("account_permissions")), map[string]string{"emails": "read"}; !maps.Equal(got, want) {
		t.Fatalf("account_permissions = %v, want %v", got, want)
	}
	if got := stringMap(d.Get("requested_permissions")); got["emails"] != "read" || len(got) != 3 {
		t.Fatalf("requested_permissions = %v, want the app's three permissions", got)
	}
}

func Test_enterpriseOrganizationAppInstallationApply(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		permissions     cty.Value
		wantInstalls    int
		wantAccountPerm map[string]string
	}{
		{
			name:            "plan with unknown permissions re-installs and learns",
			permissions:     cty.UnknownVal(cty.Map(cty.String)),
			wantInstalls:    1,
			wantAccountPerm: map[string]string{"emails": "read"},
		},
		{
			name:            "plan with known permissions doesn't re-install",
			permissions:     cty.MapVal(map[string]cty.Value{"contents": cty.StringVal("write"), "metadata": cty.StringVal("read")}),
			wantAccountPerm: map[string]string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fake := &fakeEnterpriseInstallation{
				appPermissions:          `{"contents":"write","emails":"read","metadata":"read"}`,
				installationPermissions: `{"contents":"write","metadata":"read"}`,
			}
			owner := fake.owner(t)
			r := resourceGithubEnterpriseOrganizationAppInstallation()
			state := installationState(nil)

			diff, err := r.Diff(t.Context(), state, installationConfig(), owner)
			if err != nil || diff == nil {
				t.Fatalf("Diff = %v, %v; want a diff", diff, err)
			}
			diff.RawPlan = cty.ObjectVal(map[string]cty.Value{"permissions": tt.permissions})

			newState, diags := r.Apply(t.Context(), state, diff, owner)
			if diags.HasError() {
				t.Fatalf("Apply: %v", diags)
			}
			if fake.installs != tt.wantInstalls {
				t.Fatalf("re-installs = %d, want %d", fake.installs, tt.wantInstalls)
			}
			got := map[string]string{}
			for key, value := range newState.Attributes {
				if name, ok := strings.CutPrefix(key, "account_permissions."); ok && name != "%" {
					got[name] = value
				}
			}
			if !maps.Equal(got, tt.wantAccountPerm) {
				t.Fatalf("account_permissions = %v, want %v", got, tt.wantAccountPerm)
			}
		})
	}
}

func Test_enterpriseOrganizationAppInstallationReadKeepsLearnedPermissionsWhenAppIsHidden(t *testing.T) {
	t.Parallel()
	fake := &fakeEnterpriseInstallation{appStatus: http.StatusNotFound, installationPermissions: `{"contents":"write","metadata":"read"}`}
	r := resourceGithubEnterpriseOrganizationAppInstallation()
	d := r.Data(installationState(map[string]string{"emails": "read"}))

	if diags := resourceGithubEnterpriseOrganizationAppInstallationRead(t.Context(), d, fake.owner(t)); diags.HasError() {
		t.Fatalf("Read: %v", diags)
	}
	if got, want := stringMap(d.Get("account_permissions")), map[string]string{"emails": "read"}; !maps.Equal(got, want) {
		t.Fatalf("account_permissions = %v, want %v", got, want)
	}
}

// A failed create is tainted and replaced, which would re-install an app that is already installed.
func Test_enterpriseOrganizationAppInstallationCreateSurvivesUnreadableApp(t *testing.T) {
	t.Parallel()
	fake := &fakeEnterpriseInstallation{appStatus: http.StatusBadGateway, installationPermissions: `{"contents":"write","metadata":"read"}`}
	r := resourceGithubEnterpriseOrganizationAppInstallation()
	d := r.TestResourceData()
	for key, value := range map[string]any{
		"enterprise_slug":              "example-enterprise",
		"organization":                 "example-org",
		"client_id":                    "Iv1",
		"repository_selection":         "all",
		"auto_accept_permission_drift": true,
	} {
		if err := d.Set(key, value); err != nil {
			t.Fatalf("set %s: %v", key, err)
		}
	}

	if diags := resourceGithubEnterpriseOrganizationAppInstallationCreate(t.Context(), d, fake.owner(t)); diags.HasError() {
		t.Fatalf("Create: %v", diags)
	}
	if d.Id() == "" || fake.installs != 1 {
		t.Fatalf("id = %q, installs = %d; want the installation recorded once", d.Id(), fake.installs)
	}
}
