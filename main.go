// Command terraform-provider-spike is the Terraform provider for Spike.sh.
package main

import (
	"context"
	"flag"
	"log"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"

	"github.com/spikehq/terraform-provider-spike/internal/catalog"
	"github.com/spikehq/terraform-provider-spike/internal/provider"
)

// version is set at release time by goreleaser (-X main.version=...).
var version = "dev"

func main() {
	var debug bool
	flag.BoolVar(&debug, "debug", false, "run the provider with support for debuggers like delve")
	flag.Parse()

	err := providerserver.Serve(context.Background(), provider.New(version, catalog.All()), providerserver.ServeOpts{
		Address: "registry.terraform.io/spikehq/spike",
		Debug:   debug,
	})
	if err != nil {
		log.Fatal(err.Error())
	}
}
