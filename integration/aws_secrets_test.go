package integration

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
	gaws "github.com/Octophyn/graft/secrets/aws"
	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
)

// AWS Secrets Manager, emulated by Moto: the real SDK, signing and protocol.
// The credentials are dummy values the emulator accepts.
func TestAWSSecretsManagerThroughTheApplication(t *testing.T) {
	endpoint := need(t, "GRAFT_IT_AWS_ENDPOINT")
	t.Setenv("AWS_ACCESS_KEY_ID", "test-access-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test-secret-key")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	ctx := context.Background()
	ac, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion("eu-west-1"))
	if err != nil {
		t.Fatal(err)
	}
	admin := secretsmanager.NewFromConfig(ac, func(o *secretsmanager.Options) { o.BaseEndpoint = awssdk.String(endpoint) })
	name := fmt.Sprintf("it/%d/db", time.Now().UnixNano())
	if _, err := admin.CreateSecret(ctx, &secretsmanager.CreateSecretInput{Name: awssdk.String(name),
		SecretString: awssdk.String(`{"user":"shop","password":"first-password-0123456789abcdefgh"}`)}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.DeleteSecret(ctx, &secretsmanager.DeleteSecretInput{SecretId: awssdk.String(name), ForceDeleteWithoutRecovery: awssdk.Bool(true)})
	})

	dir := t.TempDir()
	yaml := fmt.Sprintf(`secrets:
  aws:
    region: eu-west-1
    endpoint: %s
svc:
  token: ${awssm://%s#password}
`, endpoint, name)
	if err := os.WriteFile(filepath.Join(dir, "config-prod.yaml"), []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{Dir: dir, Profile: "prod"})
	if err != nil {
		t.Fatal(err)
	}
	var live *config.Dynamic[svcSettings]
	if _, err := graft.New(graft.WithLogger(quiet), graft.WithConfig(cfg), gaws.Module(),
		graft.NewModule("svc", graft.Invoke(func(c *config.Config) (err error) {
			live, err = config.NewDynamic[svcSettings](c, "svc")
			return err
		}))); err != nil {
		t.Fatal(err)
	}
	if got := live.Get().Token; got != "first-password-0123456789abcdefgh" {
		t.Fatalf("%q", got)
	}

	// Rotation (what a rotation Lambda does: a new AWSCURRENT version).
	if _, err := admin.PutSecretValue(ctx, &secretsmanager.PutSecretValueInput{SecretId: awssdk.String(name),
		SecretString: awssdk.String(`{"user":"shop","password":"second-password-0123456789abcdefgh"}`)}); err != nil {
		t.Fatal(err)
	}
	cfg.ConfigureSecrets(config.SecretSettings{RefreshInterval: time.Millisecond})
	time.Sleep(5 * time.Millisecond)
	if err := cfg.RefreshSecrets(ctx); err != nil {
		t.Fatal(err)
	}
	if got := live.Get().Token; got != "second-password-0123456789abcdefgh" {
		t.Fatalf("after rotation %q", got)
	}
	// The previous version stays readable by its stage.
	src, err := gaws.New(ctx, gaws.Config{Region: "eu-west-1", Endpoint: endpoint})
	if err != nil {
		t.Fatal(err)
	}
	v, err := src.Fetch(ctx, name+"?version_stage=AWSPREVIOUS")
	if err != nil || !strings.Contains(v.Value, "first-password") {
		t.Fatalf("AWSPREVIOUS: %v %q", err, v.Value)
	}
	// A secret that does not exist stops startup at once.
	if _, err := src.Fetch(ctx, "it/does-not-exist"); err == nil {
		t.Fatal("a missing secret must fail")
	}
}
