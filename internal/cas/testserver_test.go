package cas_test

import (
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/git"
	"github.com/stretchr/testify/require"
)

// newEmptyTestServer creates a Server that the caller can populate
// before starting. The returned cleanup is registered on the test, so
// the caller only needs to invoke Start. Useful for tests that need
// access to commit hashes, tags, or want to shut the server down
// mid-test to verify offline behavior.
func newEmptyTestServer(t *testing.T) *git.Server {
	t.Helper()

	srv, err := git.NewServer()
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close() })

	return srv
}

// startTestServer creates a local Git server with a few test files and
// returns its URL. The server is shut down when the test completes.
func startTestServer(t *testing.T) string {
	t.Helper()

	srv, err := git.NewServer()
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close() })

	require.NoError(t, srv.CommitFile(t.Context(), "README.md", []byte("# test repo"), "add readme"))
	require.NoError(t, srv.CommitFile(t.Context(), "main.tf", []byte(`resource "null_resource" "test" {}`), "add main.tf"))
	require.NoError(t, srv.CommitFile(t.Context(), "test/integration_test.go", []byte("package test"), "add test file"))

	url, err := srv.Start(t.Context())
	require.NoError(t, err)

	return url
}

// startStackTestServer creates a local Git server with a realistic stack
// repository structure and returns its URL.
//
// The repo layout is:
//
//	stacks/my-stack/terragrunt.stack.hcl   stack file with update_source_with_cas
//	units/my-service/terragrunt.hcl        unit with `//` terraform.source
//	units/leaf-service/terragrunt.hcl      unit with no-`//` terraform.source
//	modules/vpc/main.tf                    plain Terraform module
//	modules/sibling/main.tf                sibling module reachable from vpc via "../sibling"
func startStackTestServer(t *testing.T) string {
	t.Helper()

	srv, err := git.NewServer()
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close() })

	// Stack file that references sibling units via relative paths with //.
	stackHCL := []byte(`unit "service" {
  source = "../..//units/my-service"

  update_source_with_cas = true

  path = "service"
}

unit "leaf" {
  source = "../..//units/leaf-service"

  update_source_with_cas = true

  path = "leaf"
}

unit "plain" {
  source = "../../units/plain-service"
  path   = "plain"
}
`)
	// Unit file whose terraform.source references a module via "//" so the
	// synthetic tree retains the surrounding repo structure.
	unitHCL := []byte(`terraform {
  source = "../..//modules/vpc"

  update_source_with_cas = true
}
`)

	// Unit file whose terraform.source omits "//". The synthetic tree must
	// stay scoped to the leaf module and the rewritten ref must carry no
	// "//subdir" tail.
	leafUnitHCL := []byte(`terraform {
  source = "../../modules/vpc"

  update_source_with_cas = true
}
`)

	// Plain unit (no CAS flag) should remain unchanged after processing.
	plainUnitHCL := []byte(`terraform {
  source = "../../modules/vpc"
}
`)

	// OpenTofu/Terraform module referenced by the unit. It cross-references a
	// sibling module via a relative path, which only resolves if the synthetic
	// tree retains the surrounding repo structure.
	vpcMainTF := []byte(`module "sibling" {
  source = "../sibling"
}

resource "aws_vpc" "main" {
  cidr_block = "10.0.0.0/16"
}
`)

	vpcVariablesTF := []byte(`variable "name" {
  type = string
}
`)

	// Sibling module that the vpc module references via "../sibling".
	siblingMainTF := []byte(`output "name" {
  value = "sibling"
}
`)

	files := map[string][]byte{
		"stacks/my-stack/terragrunt.stack.hcl": stackHCL,
		"units/my-service/terragrunt.hcl":      unitHCL,
		"units/leaf-service/terragrunt.hcl":    leafUnitHCL,
		"units/plain-service/terragrunt.hcl":   plainUnitHCL,
		"modules/vpc/main.tf":                  vpcMainTF,
		"modules/vpc/variables.tf":             vpcVariablesTF,
		"modules/sibling/main.tf":              siblingMainTF,
	}

	require.NoError(t, srv.CommitFiles(t.Context(), files, "seed stack fixture"))

	url, err := srv.Start(t.Context())
	require.NoError(t, err)

	return url
}
