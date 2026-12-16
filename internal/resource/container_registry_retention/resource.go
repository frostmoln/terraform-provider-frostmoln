package container_registry_retention

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/resourcevalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"go.frostmoln.internal/terraform-provider-frostmoln/internal/client"
	"go.frostmoln.internal/terraform-provider-frostmoln/internal/pubid"
	"go.frostmoln.internal/terraform-provider-frostmoln/internal/scopedecl"
)

var (
	_ resource.Resource                     = &retentionResource{}
	_ resource.ResourceWithImportState      = &retentionResource{}
	_ resource.ResourceWithConfigValidators = &retentionResource{}
	_ resource.ResourceWithModifyPlan       = &retentionResource{}
)

// retentionPath is the tenant-scoped retention route. Like /registry/settings
// it stays two-segment, so the gateway's feature gate matches it.
const retentionPath = "/registry/retention"

// tagPatternRE is the API's documented pattern shape (registry OpenAPI
// RetentionPolicyInput.keepTagPatterns). It catches regex habits at plan time;
// the server stays the authority (range order, the `*` caps).
var tagPatternRE = regexp.MustCompile(`^([A-Za-z0-9_.*?-]|\[\^?([A-Za-z0-9](-[A-Za-z0-9])?)+\])+$`)

const (
	reasonNotEnabled = "REGISTRY_NOT_ENABLED"
	// reasonUnrecognized is answered on GET when the tenant's namespace holds a
	// policy whose rules this platform did not write. It is NOT an error for
	// Terraform: the policy exists, its rules are unknown, and the next PUT
	// replaces it.
	reasonUnrecognized = "RETENTION_POLICY_UNRECOGNIZED"
)

// NewResource returns a new container registry retention resource factory.
func NewResource() resource.Resource {
	return &retentionResource{}
}

type retentionResource struct {
	client *client.Client
}

func (r *retentionResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_container_registry_retention"
}

func (r *retentionResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Manages the tag-retention policy on this tenant's container registry. A tenant has one " +
			"policy, and it applies to every repository in the tenant's registry namespace.\n\n" +
			"The policy runs nightly, between 00:00 and 06:00 UTC. Images are counted per repository: each repository " +
			"is evaluated separately. Pull-through caches are never touched; they keep their own " +
			"platform-managed cleanup. Storage freed by the policy shows in the registry's usage after " +
			"the nightly run, not when you apply.\n\n" +
			"At least one of `keep_last_tagged` and `delete_untagged_after_days` must be set. A rule " +
			"that is not set keeps everything in its class. `keep_tag_patterns` protects images from " +
			"`keep_last_tagged` by tag. Applying REPLACES the whole policy, so a " +
			"policy set elsewhere (the portal or the fm CLI) is overwritten. Destroying the resource " +
			"removes the policy, after which nothing is deleted.\n\n" +
			"Setting a policy is a deferred bulk delete, so it needs permission to delete images " +
			"(`registry:artifacts:delete`) as well as `registry:settings:update`. Images it deletes " +
			"cannot be recovered.\n\n" +
			"The container registry must be enabled first (`frostmoln_container_registry`)." +
			"\n\n" + scopedecl.Summary("frostmoln_container_registry_retention"),
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Description: "The tenant id. A tenant has exactly one retention policy and its id is the tenant's.",
				Computed:    true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"keep_last_tagged": schema.Int64Attribute{
				Description: "Keep the N most recently pushed tagged images in each repository; older tagged " +
					"images are deleted. Between 1 and 1000. When unset, tagged images are never deleted.",
				Optional:   true,
				Validators: []validator.Int64{int64validator.Between(1, 1000)},
			},
			"delete_untagged_after_days": schema.Int64Attribute{
				Description: "Delete untagged images whose last push is more than this many days old. " +
					"Between 1 and 365. When unset, untagged images are never deleted.",
				Optional:   true,
				Validators: []validator.Int64{int64validator.Between(1, 365)},
			},
			"keep_tag_patterns": schema.ListAttribute{
				Description: "Tag patterns whose images are never deleted, however old. An image is kept when ANY " +
					"of its tags matches ANY pattern; an image whose EVERY tag matches also does not count towards " +
					"`keep_last_tagged` (one that also carries another tag, such as `v1.2.3` and `sha-abc`, is " +
					"kept but takes one of the N places). Patterns are globs, not regular expressions: `*` matches " +
					"any characters, `?` one character, and `[0-9]` or `[^a-z]` one character from (or not from) " +
					"a class; other characters must be tag characters (letters, digits, `_`, `.`, `-`). At most " +
					"10 patterns, three `*` in one pattern and six in all. `*` also matches a suffix, so " +
					"`v[0-9]*.[0-9]*.[0-9]*` keeps `v1.2.3-rc1` as well. Unset or `[]` means no patterns.",
				ElementType: types.StringType,
				Optional:    true,
				Validators: []validator.List{
					listvalidator.SizeAtMost(10),
					listvalidator.UniqueValues(),
					listvalidator.NoNullValues(),
					listvalidator.ValueStringsAre(
						stringvalidator.LengthBetween(1, 128),
						stringvalidator.RegexMatches(tagPatternRE,
							"must be a glob of tag characters, `*`, `?` and classes such as [0-9] or [^a-z] "+
								"(not a regular expression)"),
					),
					patternRules{},
				},
			},
		},
	}
}

// tagClassRE finds the classes in a pattern.
var tagClassRE = regexp.MustCompile(`\[\^?[^\]]*\]`)

// tagRangeRE finds the ranges in a pattern that already matches tagPatternRE.
var tagRangeRE = regexp.MustCompile(`([A-Za-z0-9])-([A-Za-z0-9])`)

// patternRules checks what tagPatternRE cannot: the API's `*` caps (they bound
// the matcher's backtracking) and that a class range ascends within one kind of
// character. It also warns on `.*`, a regular-expression habit that is a valid
// glob protecting almost nothing.
type patternRules struct{}

func (patternRules) Description(context.Context) string {
	return "at most three * in a pattern and six in all; class ranges ascend within one kind"
}

func (v patternRules) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (patternRules) ValidateList(_ context.Context, req validator.ListRequest, resp *validator.ListResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	total := 0
	for _, e := range req.ConfigValue.Elements() {
		s, ok := e.(types.String)
		if !ok || s.IsNull() || s.IsUnknown() {
			continue
		}
		p := s.ValueString()
		stars := strings.Count(p, "*")
		total += stars
		if stars > 3 {
			resp.Diagnostics.AddAttributeError(req.Path, "Too many wildcards",
				fmt.Sprintf("%q has %d `*`; a pattern can hold at most three.", p, stars))
		}
		for _, cls := range tagClassRE.FindAllString(p, -1) {
			for _, m := range tagRangeRE.FindAllStringSubmatch(cls, -1) {
				if kind(m[1][0]) != kind(m[2][0]) || m[1] > m[2] {
					resp.Diagnostics.AddAttributeError(req.Path, "Invalid character range",
						fmt.Sprintf("%q: the range %s-%s must ascend within digits, lowercase or uppercase letters.", p, m[1], m[2]))
				}
			}
		}
		if strings.Contains(p, ".*") {
			resp.Diagnostics.AddAttributeWarning(req.Path, "Tag pattern looks like a regular expression",
				fmt.Sprintf("In %q, `.` is a literal dot, so `.*` matches only a dot followed by anything. "+
					"Did you mean `*`?", p))
		}
	}
	if total > 6 {
		resp.Diagnostics.AddAttributeError(req.Path, "Too many wildcards",
			fmt.Sprintf("The patterns hold %d `*` in all; at most six are allowed.", total))
	}
}

func kind(c byte) byte {
	switch {
	case c >= 'a' && c <= 'z':
		return 'a'
	case c >= 'A' && c <= 'Z':
		return 'A'
	}
	return '0'
}

// ConfigValidators requires at least one rule: the API refuses an empty policy,
// and refusing it at plan time says so before anything is sent.
func (r *retentionResource) ConfigValidators(_ context.Context) []resource.ConfigValidator {
	return []resource.ConfigValidator{
		resourcevalidator.AtLeastOneOf(
			path.MatchRoot("keep_last_tagged"),
			path.MatchRoot("delete_untagged_after_days"),
		),
	}
}

func (r *retentionResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	c, ok := req.ProviderData.(*client.Client)
	if !ok {
		resp.Diagnostics.AddError(
			"Unexpected Resource Configure Type",
			fmt.Sprintf("Expected *client.Client, got: %T", req.ProviderData),
		)
		return
	}
	r.client = c
}

func (r *retentionResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan RetentionModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// A policy set elsewhere (portal, fm CLI) is about to be replaced. Say so.
	// Any other GET failure is left to the PUT, which reports it with a remedy.
	switch existing, err := r.get(ctx); {
	case hasReason(err, reasonUnrecognized):
		resp.Diagnostics.AddWarning("Replacing an existing retention policy",
			"This tenant already had a retention policy with rules Terraform cannot express. It has been "+
				"replaced by "+describe(plan)+".")
	case err == nil && existing.Configured != nil && *existing.Configured:
		var prev RetentionModel
		_ = prev.fromAPI(r.client.TenantID(), existing) // only rendered in a warning
		resp.Diagnostics.AddWarning("Replacing an existing retention policy",
			"This tenant already had a retention policy ("+describe(prev)+"), set outside this "+
				"configuration. It has been replaced by "+describe(plan)+".")
	}
	resp.Diagnostics.Append(r.put(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *retentionResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state RetentionModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if d := r.tenantGuard(state.ID); d != nil {
		resp.Diagnostics.Append(d)
		return
	}
	resp.Diagnostics.Append(r.put(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// put replaces the policy with m's rules and loads the server's answer into m.
func (r *retentionResource) put(ctx context.Context, m *RetentionModel) diag.Diagnostics {
	in, diags := m.toAPI(ctx)
	if diags.HasError() {
		return diags
	}
	apiResp, err := r.client.Put(ctx, r.client.TenantPath(retentionPath), in)
	if err != nil {
		if hasReason(err, reasonNotEnabled) {
			diags.AddError(
				"The container registry is not enabled for this tenant",
				"A retention policy needs an enabled registry. Enable it with the "+
					"`frostmoln_container_registry` resource (and reference it so it is created first), "+
					"or with `fm registry enable`, and apply again.\n\nError: "+err.Error(),
			)
			return diags
		}
		var apiErr *client.APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusForbidden {
			diags.AddError(
				"Not permitted to set the container registry retention policy",
				"Setting a retention policy is a deferred bulk delete, so the API key needs permission "+
					"to delete images (`registry:artifacts:delete`) as well as `registry:settings:update`."+
					"\n\nError: "+err.Error(),
			)
			return diags
		}
		diags.AddError("Failed to set the container registry retention policy", err.Error())
		return diags
	}
	policy, err := client.ParseResponse[apiRetentionPolicy](apiResp)
	if err != nil {
		diags.AddError("Failed to parse the container registry retention policy response", err.Error())
		return diags
	}
	if policy.Configured == nil || !*policy.Configured {
		diags.AddError(
			"The retention policy was not recorded",
			"The API accepted the request but did not report a configured policy. Nothing was recorded "+
				"in state; check the policy with `fm registry retention get` and apply again.",
		)
		return diags
	}
	diags.Append(m.fromAPI(r.client.TenantID(), policy)...)
	return diags
}

func (r *retentionResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state RetentionModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if d := r.tenantGuard(state.ID); d != nil {
		resp.Diagnostics.Append(d)
		return
	}

	policy, err := r.get(ctx)
	if err != nil {
		switch {
		case hasReason(err, reasonUnrecognized):
			// Configured, with rules we cannot express. Keep it and null both
			// rules: the plan then shows a diff and the next apply PUTs over it.
			// Failing the refresh here would block every plan for the tenant.
			state.ID = types.StringValue(r.client.TenantID())
			state.KeepLastTagged = types.Int64Null()
			state.DeleteUntaggedAfterDays = types.Int64Null()
			state.KeepTagPatterns = types.ListNull(types.StringType)
			resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
		case hasReason(err, reasonNotEnabled):
			// No registry, so no policy.
			resp.State.RemoveResource(ctx)
		default:
			resp.Diagnostics.AddError("Failed to read the container registry retention policy", err.Error())
		}
		return
	}
	// A missing `configured` is a contract violation, never "none": removing
	// the resource is destructive to the plan, so fail loudly instead.
	if policy.Configured == nil {
		resp.Diagnostics.AddError(
			"The retention policy response did not say whether a policy is configured",
			"The API answered without a `configured` field, which the contract requires. Terraform is "+
				"keeping the resource in state rather than treating an unreadable answer as a deletion.",
		)
		return
	}
	if !*policy.Configured {
		resp.State.RemoveResource(ctx)
		return
	}
	resp.Diagnostics.Append(state.fromAPI(r.client.TenantID(), policy)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// Delete removes the policy. The API answers 204 even when none is set, and a
// tenant with no registry has no policy to remove.
func (r *retentionResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state RetentionModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if d := r.tenantGuard(state.ID); d != nil {
		resp.Diagnostics.Append(d)
		return
	}
	if _, err := r.client.Delete(ctx, r.client.TenantPath(retentionPath)); err != nil && !hasReason(err, reasonNotEnabled) {
		resp.Diagnostics.AddError("Failed to remove the container registry retention policy", err.Error())
	}
}

// ModifyPlan warns when a plan makes the policy delete MORE than it does now:
// a new policy, a rule newly set, a rule lowered, or a tag pattern removed. Deleted images cannot be
// recovered, and the effect lands at the next nightly run, not at apply.
func (r *retentionResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return // destroy
	}
	var plan RetentionModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	// Only the rules matter: `id` is always unknown on create.
	if resp.Diagnostics.HasError() || plan.KeepLastTagged.IsUnknown() || plan.DeleteUntaggedAfterDays.IsUnknown() {
		return
	}
	// Patterns known only at apply cannot be compared: treat stored ones as
	// possibly removed, and still judge the numeric rules.
	unknownPatterns := patternsUnknown(plan.KeepTagPatterns)
	before := "no policy"
	if !req.State.Raw.IsNull() {
		var state RetentionModel
		resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
		if resp.Diagnostics.HasError() {
			return
		}
		patternRisk := len(state.patterns()) > 0 &&
			(unknownPatterns || dropsPattern(state.patterns(), plan.patterns()))
		if !tightens(state.KeepLastTagged, plan.KeepLastTagged) &&
			!tightens(state.DeleteUntaggedAfterDays, plan.DeleteUntaggedAfterDays) &&
			!patternRisk {
			return
		}
		before = describe(state)
	}
	after := describe(plan)
	if unknownPatterns {
		after = strings.Replace(after, "keep_tag_patterns = "+patternList(plan.patterns()),
			"keep_tag_patterns = (known after apply; any stored pattern missing then is removed)", 1)
	}
	resp.Diagnostics.AddWarning(
		"This retention policy change deletes more images",
		"Before: "+before+".\nAfter: "+after+".\n\nIt takes effect at the next nightly run "+
			"between 00:00 and 06:00 UTC, in every repository of this tenant's registry. Deleted images cannot be recovered.",
	)
}

// patternsUnknown reports whether the list, or any element, is unknown.
func patternsUnknown(l types.List) bool {
	if l.IsUnknown() {
		return true
	}
	for _, e := range l.Elements() {
		if e.IsUnknown() {
			return true
		}
	}
	return false
}

// tightens reports whether a rule moves from old to new in the deleting
// direction: newly set, or lowered. Both rules delete more as they go down.
func tightens(prev, next types.Int64) bool {
	return !next.IsNull() && (prev.IsNull() || next.ValueInt64() < prev.ValueInt64())
}

// dropsPattern reports whether a stored pattern is missing from the plan. A
// changed pattern counts as dropped: whether it is wider is not worth guessing.
func dropsPattern(prev, next []string) bool {
	for _, p := range prev {
		if !slices.Contains(next, p) {
			return true
		}
	}
	return false
}

// describe renders a policy's rules for a diagnostic.
func describe(m RetentionModel) string {
	rule := func(v types.Int64, unset string) string {
		if v.IsNull() || v.IsUnknown() {
			return unset
		}
		return fmt.Sprint(v.ValueInt64())
	}
	return "keep_last_tagged = " + rule(m.KeepLastTagged, "unset (no tagged image is deleted)") +
		", delete_untagged_after_days = " + rule(m.DeleteUntaggedAfterDays, "unset (no untagged image is deleted)") +
		", keep_tag_patterns = " + patternList(m.patterns())
}

func patternList(ps []string) string {
	if len(ps) == 0 {
		return "none"
	}
	return "[" + strings.Join(ps, ", ") + "]"
}

// tenantGuard refuses a state id that is not the provider's own tenant: an
// import of another id, or credentials switched under existing state, would
// otherwise read or write this tenant's policy under that id. Tenant ids are
// UUIDs or ten_ public ids (sameTenant).
func (r *retentionResource) tenantGuard(id types.String) diag.Diagnostic {
	if v := id.ValueString(); v != "" && !sameTenant(v, r.client.TenantID()) {
		return diag.NewErrorDiagnostic(
			"Retention policy belongs to another tenant",
			fmt.Sprintf("The id %q is not the provider's tenant (%q). A retention policy can only be "+
				"managed with a provider configured for its own tenant.", v, r.client.TenantID()),
		)
	}
	return nil
}

// get reads the tenant's current policy.
func (r *retentionResource) get(ctx context.Context) (*apiRetentionPolicy, error) {
	apiResp, err := r.client.Get(ctx, r.client.TenantPath(retentionPath), nil)
	if err != nil {
		return nil, err
	}
	return client.ParseResponse[apiRetentionPolicy](apiResp)
}

// ImportState takes the tenant id, the resource's only identity.
func (r *retentionResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

// hasReason reports whether err carries the given `details.reason`.
func hasReason(err error, reason string) bool {
	var apiErr *client.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	got, _ := apiErr.Details["reason"].(string)
	return got == reason
}

// sameTenant compares two tenant ids: one id in either spelling (pubid.Equal),
// or two non-public ids that differ only in case. A public id's body is base58,
// which is case-sensitive, so it never folds case.
func sameTenant(a, b string) bool {
	for _, s := range []string{a, b} {
		if _, p, ok := pubid.Canonical(s); ok && p != "" && p != "ten" {
			return false // another kind's id is never a tenant id
		}
	}
	if pubid.Equal(a, b) {
		return true
	}
	return !strings.Contains(a, "_") && !strings.Contains(b, "_") && strings.EqualFold(a, b)
}
