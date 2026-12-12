// Package doccheck keeps the documentation in DevDocs/ true to the code.
//
// Its tests generate the reference pages that are derived from the source
// (DevDocs/reference/configuration.md and DevDocs/reference/error-codes.md)
// and check every page against the code: links and anchors resolve, every
// Graft identifier and configuration key a page names exists, and every
// module and CLI command is documented. They run with the root module's
// tests (make test) and on their own with make docs-check;
// make docs-update rewrites the generated pages.
//
// It is internal to Graft's repository and has no API.
package doccheck
