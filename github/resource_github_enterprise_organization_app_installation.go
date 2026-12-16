package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/google/go-github/v92/github"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/customdiff"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
)

// maxInstallationRepositoriesPerRequest is the maximum number of repositories
// the enterprise organization-installations endpoints accept per request.
const maxInstallationRepositoriesPerRequest = 50

func resourceGithubEnterpriseOrganizationAppInstallation() *schema.Resource {
	return &schema.Resource{
		Description: "Manage the installation of a GitHub App on an organization owned by an enterprise. " +
			"The app is installed on the organization, not on the enterprise account itself; GitHub offers no API for the latter. " +
			"This resource requires GitHub Enterprise Cloud or GitHub Enterprise Server 3.19+ and an authenticated user that is an enterprise owner.",
		CreateContext: resourceGithubEnterpriseOrganizationAppInstallationCreate,
		ReadContext:   resourceGithubEnterpriseOrganizationAppInstallationRead,
		UpdateContext: resourceGithubEnterpriseOrganizationAppInstallationUpdate,
		DeleteContext: resourceGithubEnterpriseOrganizationAppInstallationDelete,
		Importer: &schema.ResourceImporter{
			StateContext: schema.ImportStatePassthroughContext,
		},

		Schema: map[string]*schema.Schema{
			"enterprise_slug": {
				Type:        schema.TypeString,
				Required:    true,
				ForceNew:    true,
				Description: "The slug of the enterprise that owns the organization.",
			},
			"organization": {
				Type:        schema.TypeString,
				Required:    true,
				ForceNew:    true,
				Description: "The login of the enterprise-owned organization to install the app on.",
			},
			"client_id": {
				Type:        schema.TypeString,
				Required:    true,
				ForceNew:    true,
				Description: "The client ID of the GitHub App to install.",
			},
			"repository_selection": {
				Type:             schema.TypeString,
				Required:         true,
				ValidateDiagFunc: validateValueFunc([]string{"all", "selected", "none"}),
				Description:      "The repositories the installation can access. Can be one of 'all', 'selected' or 'none'.",
			},
			"selected_repositories": {
				Type: schema.TypeSet,
				Elem: &schema.Schema{
					Type: schema.TypeString,
				},
				Optional:    true,
				Set:         hashRepositoryName,
				Description: "The names of the repositories the installation can access when 'repository_selection' is 'selected'.",
			},
			"installation_id": {
				Type:        schema.TypeString,
				Computed:    true,
				Description: "The ID of the installation.",
			},
			"app_slug": {
				Type:        schema.TypeString,
				Computed:    true,
				Description: "The slug of the installed app.",
			},
			"permissions": {
				Type:        schema.TypeMap,
				Elem:        &schema.Schema{Type: schema.TypeString},
				Computed:    true,
				Description: "The permissions the installation has accepted.",
			},
			"requested_permissions": {
				Type:        schema.TypeMap,
				Elem:        &schema.Schema{Type: schema.TypeString},
				Computed:    true,
				Description: "Every permission the app requests, account permissions included. Populated only when 'auto_accept_permission_drift' is 'true'.",
			},
			"account_permissions": {
				Type:     schema.TypeMap,
				Elem:     &schema.Schema{Type: schema.TypeString},
				Computed: true,
				Description: "The requested permissions that each user grants when authorizing the app, such as 'emails'. " +
					"An installation never holds them, so they are learned from what it still lacks after accepting the app's permissions, and left out of drift. " +
					"Import starts with none learned, so the first plan with 'auto_accept_permission_drift' re-installs the app once.",
			},
			"events": {
				Type:        schema.TypeList,
				Elem:        &schema.Schema{Type: schema.TypeString},
				Computed:    true,
				Description: "The webhook events the installation subscribes to.",
			},
			"auto_accept_permission_drift": {
				Type:     schema.TypeBool,
				Optional: true,
				Default:  false,
				Description: "Whether to accept the permissions the app requests when they differ from the ones the installation has accepted. " +
					"When 'true', the plan shows 'permissions' and 'account_permissions' as known after apply, and applying it re-installs the app in place, keeping 'installation_id'. " +
					"When 'false', an organization owner accepts new permissions in the GitHub UI.",
			},
		},

		CustomizeDiff: customdiff.All(
			// The API can only toggle an existing installation between 'all' and
			// 'selected'; transitions involving 'none' require a reinstall. An
			// unknown new value could resolve to 'none' during apply, so it must
			// also force replacement, or the expanded plan would disagree with
			// the initial one and Terraform would abort the apply.
			customdiff.ForceNewIf("repository_selection", func(ctx context.Context, d *schema.ResourceDiff, meta any) bool {
				if !d.NewValueKnown("repository_selection") {
					return true
				}
				oldRaw, newRaw := d.GetChange("repository_selection")
				oldValue, _ := oldRaw.(string)
				newValue, _ := newRaw.(string)
				return oldValue == "none" || newValue == "none"
			}),
			func(ctx context.Context, d *schema.ResourceDiff, meta any) error {
				// Unknown values read back as their zero value, which would
				// fail this check for configurations that are still valid.
				if !d.NewValueKnown("repository_selection") || !d.NewValueKnown("selected_repositories") {
					return nil
				}

				selection, _ := d.Get("repository_selection").(string)
				selected, _ := d.Get("selected_repositories").(*schema.Set)
				repoCount := selected.Len()
				if selection == "selected" && repoCount == 0 {
					return fmt.Errorf("'selected_repositories' must be set when 'repository_selection' is 'selected'")
				}
				if selection != "selected" && repoCount > 0 {
					return fmt.Errorf("'selected_repositories' can only be set when 'repository_selection' is 'selected'")
				}
				return nil
			},
			customizeEnterpriseOrganizationAppInstallationPermissionDrift,
		),
	}
}

// customizeEnterpriseOrganizationAppInstallationPermissionDrift plans a re-install when the app requests permissions
// the installation doesn't hold. What it then holds, and which requested permissions only users grant, is known after apply.
func customizeEnterpriseOrganizationAppInstallationPermissionDrift(ctx context.Context, d *schema.ResourceDiff, meta any) error {
	if d.Id() == "" || !d.NewValueKnown("auto_accept_permission_drift") {
		return nil
	}
	if autoAccept, _ := d.Get("auto_accept_permission_drift").(bool); !autoAccept {
		return nil
	}
	owner, _ := meta.(*Owner)
	appSlug, _ := d.Get("app_slug").(string)
	if owner == nil || appSlug == "" {
		return nil
	}

	requested, err := appRequestedPermissions(ctx, owner.v3client, appSlug)
	if err != nil {
		return err
	}
	if requested == nil {
		return fmt.Errorf("auto_accept_permission_drift needs to read the permissions app %s requests, but the token can't see the app", appSlug)
	}
	held := stringMap(d.Get("permissions"))
	account := stringMap(d.Get("account_permissions"))
	installable := withoutPermissions(requested, account)
	if !permissionsDrifted(held, installable) {
		return nil
	}

	tflog.Info(ctx, "App requests permissions the installation has not accepted", map[string]any{
		"app_slug":            appSlug,
		"held":                held,
		"requested":           requested,
		"account_permissions": account,
	})
	for _, key := range []string{"permissions", "account_permissions", "events"} {
		if err := d.SetNewComputed(key); err != nil {
			return err
		}
	}
	return nil
}

// appRequestedPermissions reads every permission the app requests, account permissions included.
// An app the token can't see returns nil, so refresh still works and the drift check can say why it can't run.
func appRequestedPermissions(ctx context.Context, client *github.Client, appSlug string) (map[string]string, error) {
	app, _, err := client.Apps.Get(ctx, appSlug)
	if err != nil {
		var ghErr *github.ErrorResponse
		if errors.As(err, &ghErr) && ghErr.Response != nil && ghErr.Response.StatusCode == http.StatusNotFound {
			return nil, nil
		}
		return nil, fmt.Errorf("reading the permissions app %s requests: %w", appSlug, err)
	}
	requested, err := installationPermissionsMap(app.Permissions)
	if err != nil {
		return nil, fmt.Errorf("reading the permissions app %s requests: %w", appSlug, err)
	}
	return requested, nil
}

func withoutPermissions(permissions, exclude map[string]string) map[string]string {
	out := make(map[string]string, len(permissions))
	for name, level := range permissions {
		if _, ok := exclude[name]; !ok {
			out[name] = level
		}
	}
	return out
}

// accountPermissions works out which requested permissions each user grants when authorizing the app, so no
// installation ever holds them. Nil requested means the app wasn't read, which says nothing about what was learned.
// Right after the app's permissions are accepted, whatever is still missing is an account permission. Otherwise a
// learned one the installation now holds was never one, so it is dropped and counts toward drift again.
func accountPermissions(learned, requested, held map[string]string, justAccepted bool) map[string]string {
	if requested == nil {
		return learned
	}
	if justAccepted {
		return withoutPermissions(requested, held)
	}
	account := map[string]string{}
	for name := range learned {
		level, stillRequested := requested[name]
		if _, nowHeld := held[name]; stillRequested && !nowHeld {
			account[name] = level
		}
	}
	return account
}

func stringMap(raw any) map[string]string {
	values, _ := raw.(map[string]any)
	out := make(map[string]string, len(values))
	for k, v := range values {
		out[k], _ = v.(string)
	}
	return out
}

// installationPermissionsMap converts every permission go-github knows, unlike
// flattenInstallationPermissions, which lists a subset and would hide drift in the rest.
func installationPermissionsMap(perms *github.InstallationPermissions) (map[string]string, error) {
	permissions := map[string]string{}
	if perms == nil {
		return permissions, nil
	}
	raw, err := json.Marshal(perms)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &permissions); err != nil {
		return nil, err
	}
	return permissions, nil
}

// Nothing held yet means the installation hasn't been read, not that it has no permissions.
func permissionsDrifted(held, installable map[string]string) bool {
	if len(held) == 0 {
		return false
	}
	return !maps.Equal(held, installable)
}

func resourceGithubEnterpriseOrganizationAppInstallationCreate(ctx context.Context, d *schema.ResourceData, meta any) diag.Diagnostics {
	owner, _ := meta.(*Owner)
	client := owner.v3client

	enterpriseSlug, _ := d.Get("enterprise_slug").(string)
	org, _ := d.Get("organization").(string)
	clientID, _ := d.Get("client_id").(string)
	selection, _ := d.Get("repository_selection").(string)

	selected, _ := d.Get("selected_repositories").(*schema.Set)
	repositories := expandStringList(selected.List())

	// The install endpoint accepts at most maxInstallationRepositoriesPerRequest
	// repositories; any remainder is granted with follow-up requests.
	initial := repositories
	var remainder []string
	if len(repositories) > maxInstallationRepositoriesPerRequest {
		initial = repositories[:maxInstallationRepositoriesPerRequest]
		remainder = repositories[maxInstallationRepositoriesPerRequest:]
	}

	req := github.InstallAppRequest{
		ClientID:            clientID,
		RepositorySelection: selection,
		Repositories:        initial,
	}

	tflog.Debug(ctx, "Installing app on enterprise-owned organization", map[string]any{
		"client_id":  clientID,
		"org":        org,
		"enterprise": enterpriseSlug,
	})
	installation, _, err := client.Enterprise.InstallApp(ctx, enterpriseSlug, org, req)
	if err != nil {
		return diag.FromErr(err)
	}

	// Record the installation in state as soon as the app is installed, so a
	// failure while granting the remaining repositories leaves a recoverable
	// resource rather than an orphaned installation. Delete resolves the
	// installation through 'installation_id', so it has to be set here too.
	id, err := buildID(enterpriseSlug, org, clientID)
	if err != nil {
		return diag.FromErr(err)
	}
	d.SetId(id)
	if err := d.Set("installation_id", strconv.FormatInt(installation.GetID(), 10)); err != nil {
		return diag.FromErr(err)
	}
	if err := d.Set("app_slug", installation.GetAppSlug()); err != nil {
		return diag.FromErr(err)
	}
	permissions, err := installationPermissionsMap(installation.Permissions)
	if err != nil {
		return diag.FromErr(err)
	}
	if err := d.Set("permissions", permissions); err != nil {
		return diag.FromErr(err)
	}
	if err := d.Set("events", installation.Events); err != nil {
		return diag.FromErr(err)
	}
	if err := addEnterpriseOrganizationAppInstallationRepositories(ctx, client, enterpriseSlug, org, installation.GetID(), remainder); err != nil {
		return diag.FromErr(err)
	}

	// The app is installed by now, so failing here would taint it and the next apply would re-install it with a new ID.
	// The next plan's drift check reads the app again and reports the error there.
	requested, err := requestedPermissionsIfAutoAccept(ctx, client, d, installation.GetAppSlug())
	if err != nil {
		tflog.Warn(ctx, "Could not read the permissions the app requests after installing it", map[string]any{
			"app_slug": installation.GetAppSlug(),
			"error":    err.Error(),
		})
	}
	if err := setRequestedAndAccountPermissions(d, requested, accountPermissions(nil, requested, permissions, true)); err != nil {
		return diag.FromErr(err)
	}

	return nil
}

func resourceGithubEnterpriseOrganizationAppInstallationRead(ctx context.Context, d *schema.ResourceData, meta any) diag.Diagnostics {
	owner, _ := meta.(*Owner)
	client := owner.v3client

	enterpriseSlug, org, clientID, err := parseID3(d.Id())
	if err != nil {
		return diag.FromErr(err)
	}

	installation, err := findEnterpriseOrganizationAppInstallation(ctx, owner, enterpriseSlug, org, clientID)
	if err != nil {
		var ghErr *github.ErrorResponse
		if errors.As(err, &ghErr) && ghErr.Response.StatusCode == http.StatusNotFound {
			tflog.Info(ctx, "Removing enterprise app installation from state because it no longer exists in GitHub", map[string]any{
				"id": d.Id(),
			})
			d.SetId("")
			return nil
		}
		return diag.FromErr(err)
	}
	if installation == nil {
		tflog.Info(ctx, "Removing enterprise app installation from state because it no longer exists in GitHub", map[string]any{
			"id": d.Id(),
		})
		d.SetId("")
		return nil
	}

	if err := d.Set("enterprise_slug", enterpriseSlug); err != nil {
		return diag.FromErr(err)
	}
	if err := d.Set("organization", org); err != nil {
		return diag.FromErr(err)
	}
	if err := d.Set("client_id", clientID); err != nil {
		return diag.FromErr(err)
	}
	if err := d.Set("repository_selection", installation.GetRepositorySelection()); err != nil {
		return diag.FromErr(err)
	}
	if err := d.Set("installation_id", strconv.FormatInt(installation.GetID(), 10)); err != nil {
		return diag.FromErr(err)
	}
	if err := d.Set("app_slug", installation.GetAppSlug()); err != nil {
		return diag.FromErr(err)
	}
	permissions, err := installationPermissionsMap(installation.Permissions)
	if err != nil {
		return diag.FromErr(err)
	}
	if err := d.Set("permissions", permissions); err != nil {
		return diag.FromErr(err)
	}
	if err := d.Set("events", installation.Events); err != nil {
		return diag.FromErr(err)
	}
	requested, err := requestedPermissionsIfAutoAccept(ctx, client, d, installation.GetAppSlug())
	if err != nil {
		return diag.FromErr(err)
	}
	account := accountPermissions(stringMap(d.Get("account_permissions")), requested, permissions, false)
	if err := setRequestedAndAccountPermissions(d, requested, account); err != nil {
		return diag.FromErr(err)
	}
	// Import leaves the flag unset; record its default so an imported resource plans no change.
	if err := d.Set("auto_accept_permission_drift", d.Get("auto_accept_permission_drift")); err != nil {
		return diag.FromErr(err)
	}

	selectedRepositories := []string{}
	if installation.GetRepositorySelection() == "selected" {
		opts := &github.ListOptions{PerPage: owner.maxPerPage}
		for repo, err := range client.Enterprise.ListRepositoriesForOrgAppInstallationIter(ctx, enterpriseSlug, org, installation.GetID(), opts) {
			if err != nil {
				return diag.FromErr(err)
			}
			selectedRepositories = append(selectedRepositories, repo.GetName())
		}
	}
	if err := d.Set("selected_repositories", flattenStringList(selectedRepositories)); err != nil {
		return diag.FromErr(err)
	}

	return nil
}

func resourceGithubEnterpriseOrganizationAppInstallationUpdate(ctx context.Context, d *schema.ResourceData, meta any) diag.Diagnostics {
	owner, _ := meta.(*Owner)
	client := owner.v3client

	enterpriseSlug, org, _, err := parseID3(d.Id())
	if err != nil {
		return diag.FromErr(err)
	}

	installationIDString, _ := d.Get("installation_id").(string)
	installationID, err := strconv.ParseInt(installationIDString, 10, 64)
	if err != nil {
		return diag.FromErr(unconvertibleIdErr(installationIDString, err))
	}

	if d.HasChange("repository_selection") {
		selection, _ := d.Get("repository_selection").(string)
		req := github.UpdateAppInstallationRepositoriesRequest{
			RepositorySelection: new(selection),
		}
		var remainder []string
		if selection == "selected" {
			selected, _ := d.Get("selected_repositories").(*schema.Set)
			repositories := expandStringList(selected.List())
			// The toggle endpoint accepts at most
			// maxInstallationRepositoriesPerRequest repositories; any remainder
			// is granted with follow-up requests.
			req.Repositories = repositories
			if len(repositories) > maxInstallationRepositoriesPerRequest {
				req.Repositories = repositories[:maxInstallationRepositoriesPerRequest]
				remainder = repositories[maxInstallationRepositoriesPerRequest:]
			}
		}

		tflog.Debug(ctx, "Updating repository selection for enterprise app installation", map[string]any{
			"selection":       selection,
			"installation_id": installationID,
			"org":             org,
			"enterprise":      enterpriseSlug,
		})
		_, _, err := client.Enterprise.UpdateAppInstallationRepositories(ctx, enterpriseSlug, org, installationID, req)
		if err != nil {
			return diag.FromErr(err)
		}

		if err := addEnterpriseOrganizationAppInstallationRepositories(ctx, client, enterpriseSlug, org, installationID, remainder); err != nil {
			return diag.FromErr(err)
		}
	} else if d.HasChange("selected_repositories") {
		oldRaw, newRaw := d.GetChange("selected_repositories")
		oldSet, _ := oldRaw.(*schema.Set)
		newSet, _ := newRaw.(*schema.Set)

		// Add before removing so the installation never has an empty selection.
		toAdd := expandStringList(newSet.Difference(oldSet).List())
		if err := addEnterpriseOrganizationAppInstallationRepositories(ctx, client, enterpriseSlug, org, installationID, toAdd); err != nil {
			return diag.FromErr(err)
		}

		toRemove := expandStringList(oldSet.Difference(newSet).List())
		for chunk := range slices.Chunk(toRemove, maxInstallationRepositoriesPerRequest) {
			tflog.Debug(ctx, "Revoking enterprise app installation access to repositories", map[string]any{
				"installation_id": installationID,
				"org":             org,
				"enterprise":      enterpriseSlug,
				"repositories":    chunk,
			})
			_, _, err := client.Enterprise.RemoveRepositoriesFromAppInstallation(ctx, enterpriseSlug, org, installationID, github.AppInstallationRepositoriesRequest{Repositories: chunk})
			if err != nil {
				return diag.FromErr(err)
			}
		}
	}

	accepting := planAcceptsPermissions(d)
	if accepting {
		if err := acceptEnterpriseOrganizationAppInstallationPermissions(ctx, client, d, enterpriseSlug, org, installationID); err != nil {
			return diag.FromErr(err)
		}
	}

	if diags := resourceGithubEnterpriseOrganizationAppInstallationRead(ctx, d, meta); diags.HasError() {
		return diags
	}
	if !accepting {
		return nil
	}

	// Read only keeps or drops what was learned before; the re-install is what reveals new account permissions.
	appSlug, _ := d.Get("app_slug").(string)
	requested, err := appRequestedPermissions(ctx, client, appSlug)
	if err != nil {
		return diag.FromErr(err)
	}
	held := stringMap(d.Get("permissions"))
	if err := setRequestedAndAccountPermissions(d, requested, accountPermissions(stringMap(d.Get("account_permissions")), requested, held, true)); err != nil {
		return diag.FromErr(err)
	}
	return nil
}

// planAcceptsPermissions relies on the drift check being the only thing that leaves 'permissions' unknown in an
// update plan, so a re-install never accepts permissions the plan didn't show.
func planAcceptsPermissions(d *schema.ResourceData) bool {
	autoAccept, _ := d.Get("auto_accept_permission_drift").(bool)
	plan := d.GetRawPlan()
	return autoAccept && !plan.IsNull() && !plan.GetAttr("permissions").IsKnown()
}

// requestedPermissionsIfAutoAccept returns nil, meaning the app wasn't read, when nothing would use it. That way an
// app the token can't read never fails a refresh for a resource that doesn't auto-accept.
func requestedPermissionsIfAutoAccept(ctx context.Context, client *github.Client, d *schema.ResourceData, appSlug string) (map[string]string, error) {
	if autoAccept, _ := d.Get("auto_accept_permission_drift").(bool); !autoAccept || appSlug == "" {
		return nil, nil
	}
	return appRequestedPermissions(ctx, client, appSlug)
}

func setRequestedAndAccountPermissions(d *schema.ResourceData, requested, account map[string]string) error {
	if requested == nil {
		requested = map[string]string{}
	}
	if err := d.Set("requested_permissions", requested); err != nil {
		return err
	}
	return d.Set("account_permissions", account)
}

// acceptEnterpriseOrganizationAppInstallationPermissions re-installs the app in place, which accepts
// the permissions it requests. It runs after the repository changes and sends the same selection, so
// whether the install call replaces or extends the selection, the installation ends up as configured.
func acceptEnterpriseOrganizationAppInstallationPermissions(ctx context.Context, client *github.Client, d *schema.ResourceData, enterpriseSlug, org string, installationID int64) error {
	clientID, _ := d.Get("client_id").(string)
	selection, _ := d.Get("repository_selection").(string)
	selected, _ := d.Get("selected_repositories").(*schema.Set)
	repositories := expandStringList(selected.List())

	initial := repositories
	var remainder []string
	if len(repositories) > maxInstallationRepositoriesPerRequest {
		initial = repositories[:maxInstallationRepositoriesPerRequest]
		remainder = repositories[maxInstallationRepositoriesPerRequest:]
	}

	tflog.Info(ctx, "Accepting the permissions the app requests by re-installing it", map[string]any{
		"client_id":       clientID,
		"installation_id": installationID,
		"org":             org,
		"enterprise":      enterpriseSlug,
	})
	installation, _, err := client.Enterprise.InstallApp(ctx, enterpriseSlug, org, github.InstallAppRequest{
		ClientID:            clientID,
		RepositorySelection: selection,
		Repositories:        initial,
	})
	if err != nil {
		return fmt.Errorf("accepting the permissions of app %s on %s: %w", clientID, org, err)
	}
	if installation.GetID() != installationID {
		return fmt.Errorf("re-installing app %s on %s created installation %d instead of updating %d", clientID, org, installation.GetID(), installationID)
	}

	return addEnterpriseOrganizationAppInstallationRepositories(ctx, client, enterpriseSlug, org, installationID, remainder)
}

func resourceGithubEnterpriseOrganizationAppInstallationDelete(ctx context.Context, d *schema.ResourceData, meta any) diag.Diagnostics {
	owner, _ := meta.(*Owner)
	client := owner.v3client

	enterpriseSlug, org, clientID, err := parseID3(d.Id())
	if err != nil {
		return diag.FromErr(err)
	}

	installationIDString, _ := d.Get("installation_id").(string)
	installationID, err := strconv.ParseInt(installationIDString, 10, 64)
	if err != nil {
		return diag.FromErr(unconvertibleIdErr(installationIDString, err))
	}

	tflog.Debug(ctx, "Uninstalling app from enterprise-owned organization", map[string]any{
		"client_id":       clientID,
		"installation_id": installationID,
		"org":             org,
		"enterprise":      enterpriseSlug,
	})
	_, err = client.Enterprise.UninstallApp(ctx, enterpriseSlug, org, installationID)
	if err != nil {
		var ghErr *github.ErrorResponse
		if errors.As(err, &ghErr) && ghErr.Response.StatusCode == http.StatusNotFound {
			return nil
		}
		return diag.FromErr(err)
	}

	return nil
}

// addEnterpriseOrganizationAppInstallationRepositories grants an installation
// access to the given repositories, in chunks the API accepts.
func addEnterpriseOrganizationAppInstallationRepositories(ctx context.Context, client *github.Client, enterpriseSlug, org string, installationID int64, repositories []string) error {
	for chunk := range slices.Chunk(repositories, maxInstallationRepositoriesPerRequest) {
		tflog.Debug(ctx, "Granting enterprise app installation access to repositories", map[string]any{
			"installation_id": installationID,
			"org":             org,
			"enterprise":      enterpriseSlug,
			"repositories":    chunk,
		})
		_, _, err := client.Enterprise.AddRepositoriesToAppInstallation(ctx, enterpriseSlug, org, installationID, github.AppInstallationRepositoriesRequest{Repositories: chunk})
		if err != nil {
			return err
		}
	}

	return nil
}

// findEnterpriseOrganizationAppInstallation returns the installation of the app
// with the given client ID on an enterprise-owned organization, or nil if the
// app is not installed.
func findEnterpriseOrganizationAppInstallation(ctx context.Context, owner *Owner, enterpriseSlug, org, clientID string) (*github.Installation, error) {
	opts := &github.ListOptions{PerPage: owner.maxPerPage}
	for installation, err := range owner.v3client.Enterprise.ListAppInstallationsIter(ctx, enterpriseSlug, org, opts) {
		if err != nil {
			return nil, err
		}
		if installation.GetClientID() == clientID {
			return installation, nil
		}
	}

	return nil, nil
}

// hashRepositoryName hashes case-insensitively because GitHub repository names are; otherwise a
// casing difference between config and the API would add and then revoke the same repository.
func hashRepositoryName(v any) int {
	name, _ := v.(string)
	return schema.HashString(strings.ToLower(name))
}
