// Package container_registry_retention implements the
// frostmoln_container_registry_retention Terraform resource — the tenant's
// single tag-retention policy on its repository namespace.
package container_registry_retention

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// RetentionModel is the Terraform state model. ID is the tenant id: there is
// exactly one policy per tenant and it has no identifier of its own.
type RetentionModel struct {
	ID                      types.String `tfsdk:"id"`
	KeepLastTagged          types.Int64  `tfsdk:"keep_last_tagged"`
	DeleteUntaggedAfterDays types.Int64  `tfsdk:"delete_untagged_after_days"`
	KeepTagPatterns         types.List   `tfsdk:"keep_tag_patterns"`
}

// apiRetentionPolicy is the GET/PUT response body.
type apiRetentionPolicy struct {
	// Configured is a POINTER so an absent field is not read as "no policy":
	// Read removes the resource on false, so a decoded zero value would drop
	// it from state on any envelope drift.
	Configured              *bool    `json:"configured"`
	KeepLastTagged          *int64   `json:"keepLastTagged,omitempty"`
	DeleteUntaggedAfterDays *int64   `json:"deleteUntaggedAfterDays,omitempty"`
	KeepTagPatterns         []string `json:"keepTagPatterns,omitempty"`
}

// apiRetentionInput is the PUT body. PUT REPLACES the policy and an omitted
// field clears that rule, so a null attribute is sent as an omitted field.
//
// KeepTagPatterns is the exception: the API KEEPS stored patterns when the
// field is omitted, so it is always sent, [] for an unset attribute, or
// removing the attribute could never remove the patterns.
type apiRetentionInput struct {
	KeepLastTagged          *int64   `json:"keepLastTagged,omitempty"`
	DeleteUntaggedAfterDays *int64   `json:"deleteUntaggedAfterDays,omitempty"`
	KeepTagPatterns         []string `json:"keepTagPatterns"`
}

func (m *RetentionModel) toAPI(ctx context.Context) (apiRetentionInput, diag.Diagnostics) {
	in := apiRetentionInput{
		KeepLastTagged:          m.KeepLastTagged.ValueInt64Pointer(),
		DeleteUntaggedAfterDays: m.DeleteUntaggedAfterDays.ValueInt64Pointer(),
		KeepTagPatterns:         []string{},
	}
	var diags diag.Diagnostics
	if !m.KeepTagPatterns.IsNull() && !m.KeepTagPatterns.IsUnknown() {
		diags = m.KeepTagPatterns.ElementsAs(ctx, &in.KeepTagPatterns, false)
	}
	return in, diags
}

// fromAPI loads the server's policy into m. The API leaves keepTagPatterns out
// when there are none, so "none" keeps m's own spelling of it: a known empty
// list stays [], anything else becomes null. Otherwise `keep_tag_patterns = []`
// would read back as null and show a diff on every plan.
func (m *RetentionModel) fromAPI(tenantID string, p *apiRetentionPolicy) diag.Diagnostics {
	m.ID = types.StringValue(tenantID)
	m.KeepLastTagged = types.Int64PointerValue(p.KeepLastTagged)
	m.DeleteUntaggedAfterDays = types.Int64PointerValue(p.DeleteUntaggedAfterDays)
	if len(p.KeepTagPatterns) == 0 {
		if !m.KeepTagPatterns.IsNull() && !m.KeepTagPatterns.IsUnknown() && len(m.KeepTagPatterns.Elements()) == 0 {
			m.KeepTagPatterns = types.ListValueMust(types.StringType, nil)
		} else {
			m.KeepTagPatterns = types.ListNull(types.StringType)
		}
		return nil
	}
	var diags diag.Diagnostics
	m.KeepTagPatterns, diags = types.ListValueFrom(context.Background(), types.StringType, p.KeepTagPatterns)
	return diags
}

// patterns returns m's patterns; nil when null or unknown.
func (m RetentionModel) patterns() []string {
	if m.KeepTagPatterns.IsNull() || m.KeepTagPatterns.IsUnknown() {
		return nil
	}
	out := make([]string, 0, len(m.KeepTagPatterns.Elements()))
	for _, e := range m.KeepTagPatterns.Elements() {
		if s, ok := e.(types.String); ok && !s.IsNull() && !s.IsUnknown() {
			out = append(out, s.ValueString())
		}
	}
	return out
}
