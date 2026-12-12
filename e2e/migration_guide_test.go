package e2e

import "testing"

// The testing snippet in DevDocs/guides/migrating-from-spring.md, as written.
func TestMigrationGuideTestingSnippet(t *testing.T) {
	app := startHarness(t)
	app.POST("/api/v1/users").JSON(map[string]any{"name": "Ada Lovelace", "email": "ada@example.com"}).ExpectStatus(201)
	app.GET("/api/v1/users/999").ExpectStatus(404).ExpectError("USER_NOT_FOUND")
	// ...and the claims the guide makes about validation: every violation at
	// once, 422 for a readable-but-unacceptable value, 400 for an unreadable one.
	app.POST("/api/v1/users").JSON(map[string]any{"name": "A", "email": "nope"}).ExpectStatus(422).ExpectError("VALIDATION_FAILED").ExpectBodyContains("name").ExpectBodyContains("email")
	app.POST("/api/v1/users").Body("application/json", `{"name":`).ExpectStatus(400)
}
