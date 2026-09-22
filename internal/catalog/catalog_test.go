package catalog_test

import (
	"context"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/resource"

	"github.com/spikehq/terraform-provider-spike/internal/catalog"
)

// Every schema must pass the framework's own implementation checks, and every
// type name must be unique: a duplicate would make the provider fail to start.
func TestEverySchemaIsValidAndEveryTypeNameUnique(t *testing.T) {
	ctx := context.Background()
	seen := map[string]bool{}

	for _, newResource := range catalog.All().Resources {
		instance := newResource()
		var metadata resource.MetadataResponse
		instance.Metadata(ctx, resource.MetadataRequest{ProviderTypeName: "spike"}, &metadata)
		var schema resource.SchemaResponse
		instance.Schema(ctx, resource.SchemaRequest{}, &schema)

		if schema.Diagnostics.HasError() {
			t.Errorf("resource %s schema: %v", metadata.TypeName, schema.Diagnostics)
		}
		if diagnostics := schema.Schema.ValidateImplementation(ctx); diagnostics.HasError() {
			t.Errorf("resource %s schema implementation: %v", metadata.TypeName, diagnostics)
		}
		if seen["resource "+metadata.TypeName] {
			t.Errorf("resource %s is registered twice", metadata.TypeName)
		}
		seen["resource "+metadata.TypeName] = true
	}

	for _, newDataSource := range catalog.All().DataSources {
		instance := newDataSource()
		var metadata datasource.MetadataResponse
		instance.Metadata(ctx, datasource.MetadataRequest{ProviderTypeName: "spike"}, &metadata)
		var schema datasource.SchemaResponse
		instance.Schema(ctx, datasource.SchemaRequest{}, &schema)

		if schema.Diagnostics.HasError() {
			t.Errorf("data source %s schema: %v", metadata.TypeName, schema.Diagnostics)
		}
		if diagnostics := schema.Schema.ValidateImplementation(ctx); diagnostics.HasError() {
			t.Errorf("data source %s schema implementation: %v", metadata.TypeName, diagnostics)
		}
		if seen["data "+metadata.TypeName] {
			t.Errorf("data source %s is registered twice", metadata.TypeName)
		}
		seen["data "+metadata.TypeName] = true
	}

	if len(seen) != 14 {
		t.Errorf("catalog serves %d types, want 14 (6 resources, 8 data sources)", len(seen))
	}
}
