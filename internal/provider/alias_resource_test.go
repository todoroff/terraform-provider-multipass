package provider

import (
	"context"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/todoroff/terraform-provider-multipass/internal/models"
	"github.com/todoroff/terraform-provider-multipass/internal/multipasscli"
)

type contextAliasClient struct {
	multipasscli.Client
	active string
	calls  []string
}

func (c *contextAliasClient) CurrentAliasContext(context.Context) (string, error) {
	return c.active, nil
}
func (c *contextAliasClient) ListAliases(context.Context, bool) ([]models.Alias, error) {
	return []models.Alias{{Context: "dev", Name: "shell", Instance: "dev-vm"}, {Context: "prod", Name: "shell", Instance: "prod-vm"}}, nil
}
func (c *contextAliasClient) DeleteAlias(_ context.Context, name string) error {
	c.calls = append(c.calls, name)
	return nil
}
func (c *contextAliasClient) CreateAlias(_ context.Context, a models.Alias) error {
	c.calls = append(c.calls, a.Context+"."+a.Name)
	return nil
}

func TestAliasRejectsInvalidArgumentsBeforeDeletion(t *testing.T) {
	ctx := context.Background()
	for _, field := range []string{"name", "instance", "command"} {
		t.Run(field, func(t *testing.T) {
			client := &contextAliasClient{active: "dev"}
			r := &aliasResource{client: client}
			s := resourceSchema(r)
			values := map[string]any{"name": "shell", "instance": "vm", "command": "ls"}
			values[field] = ""
			server := providerserver.NewProtocol6(New("test")())()
			resp, err := server.ValidateResourceConfig(ctx, &tfprotov6.ValidateResourceConfigRequest{
				TypeName: "multipass_alias", Config: dynamicValue(t, resourceValue(s, values)),
			})
			if err != nil {
				t.Fatal(err)
			}
			rejected := false
			for _, d := range resp.Diagnostics {
				if d.Severity == tfprotov6.DiagnosticSeverityError {
					rejected = true
				}
			}
			if !rejected {
				t.Errorf("configuration accepted empty %s", field)
			}

			// A value may be unknown during validation and resolve to an
			// empty string only at apply time.
			state := tfsdk.State{Schema: s, Raw: resourceValue(s, map[string]any{
				"id": "dev.shell", "name": "shell", "instance": "vm", "context": "dev", "command": "bash",
			})}
			values["id"], values["context"] = "dev.shell", "dev"
			for _, invalid := range []any{"", tftypes.UnknownValue} {
				values[field] = invalid
				plan := tfsdk.Plan{Schema: s, Raw: resourceValue(s, values)}
				update := resource.UpdateResponse{State: state}
				r.Update(ctx, resource.UpdateRequest{State: state, Plan: plan}, &update)
				if !update.Diagnostics.HasError() || len(client.calls) != 0 {
					t.Fatalf("invalid %s mutated aliases: %v, diagnostics: %v", field, client.calls, update.Diagnostics)
				}
			}
		})
	}
}

func TestAliasContextOwnership(t *testing.T) {
	ctx := context.Background()
	c := &contextAliasClient{active: "prod"}
	r := &aliasResource{client: c}
	s := resourceSchema(r)
	values := map[string]any{"id": "dev.shell", "name": "shell", "context": "dev", "instance": "dev-vm", "command": "bash"}
	state := tfsdk.State{Schema: s, Raw: resourceValue(s, values)}
	read := resource.ReadResponse{State: state}
	r.Read(ctx, resource.ReadRequest{State: state}, &read)
	if read.Diagnostics.HasError() {
		t.Fatal(read.Diagnostics)
	}
	var got aliasResourceModel
	if d := read.State.Get(ctx, &got); d.HasError() {
		t.Fatal(d)
	}
	if got.Instance.ValueString() != "dev-vm" {
		t.Fatal(got)
	}
	update := resource.UpdateResponse{State: state}
	r.Update(ctx, resource.UpdateRequest{Plan: tfsdk.Plan{Schema: s, Raw: state.Raw}, State: state}, &update)
	if !update.Diagnostics.HasError() || len(c.calls) != 0 {
		t.Fatal("wrong-context update mutated aliases")
	}
	deleted := resource.DeleteResponse{State: state}
	r.Delete(ctx, resource.DeleteRequest{State: state}, &deleted)
	if deleted.Diagnostics.HasError() || len(c.calls) != 1 || c.calls[0] != "dev.shell" {
		t.Fatalf("%v %v", c.calls, deleted.Diagnostics)
	}
	delete(values, "context")
	delete(values, "id")
	delete(values, "instance")
	legacy := tfsdk.State{Schema: s, Raw: resourceValue(s, values)}
	read = resource.ReadResponse{State: legacy}
	r.Read(ctx, resource.ReadRequest{State: legacy}, &read)
	if !read.Diagnostics.HasError() {
		t.Fatal("ambiguous import selected an arbitrary context")
	}
	values["instance"] = "dev-vm"
	legacy.Raw = resourceValue(s, values)
	read = resource.ReadResponse{State: legacy}
	r.Read(ctx, resource.ReadRequest{State: legacy}, &read)
	if read.Diagnostics.HasError() {
		t.Fatal(read.Diagnostics)
	}
	if d := read.State.Get(ctx, &got); d.HasError() {
		t.Fatal(d)
	}
	if got.Context.ValueString() != "dev" || got.ID.ValueString() != "dev.shell" {
		t.Fatal(got)
	}
	c.active = "dev"
	c.calls = nil
	update = resource.UpdateResponse{State: read.State}
	r.Update(ctx, resource.UpdateRequest{Plan: tfsdk.Plan{Schema: s, Raw: read.State.Raw}, State: read.State}, &update)
	if update.Diagnostics.HasError() || len(c.calls) != 2 || c.calls[0] != "dev.shell" || c.calls[1] != "dev.shell" {
		t.Fatalf("%v %v", c.calls, update.Diagnostics)
	}
}
