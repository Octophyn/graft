package integration

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/Octophyn/graft/config"
	gaws "github.com/Octophyn/graft/secrets/aws"
	gazure "github.com/Octophyn/graft/secrets/azure"
	ggcp "github.com/Octophyn/graft/secrets/gcp"
)

// Real clouds, opt-in: each test reads one secret you name, with the
// credentials of your environment (an AWS profile or role, gcloud's
// application default login, az login or a managed identity). Nothing is
// written; the value is not printed. Run, for example:
//
//	GRAFT_CLOUD_AWS_SECRET=prod/shop/db AWS_REGION=eu-west-1 \
//	GRAFT_CLOUD_GCP_SECRET=projects/shop-prod/secrets/db \
//	GRAFT_CLOUD_AZURE_SECRET=shop-vault/db \
//	go test -run TestRealCloud ./integration
//
// These variables are not GRAFT_IT_*: make integration never needs them.
func cloudSecret(t *testing.T, env string) string {
	t.Helper()
	ref := os.Getenv(env)
	if ref == "" {
		t.Skipf("%s not set: the real-cloud test is opt-in", env)
	}
	return ref
}

func checkRealSecret(t *testing.T, src config.SecretSource, ref string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	v, err := src.Fetch(ctx, ref)
	if err != nil {
		t.Fatalf("reading %s: %v", ref, err)
	}
	if v.Value == "" {
		t.Fatalf("%s is empty", ref)
	}
	t.Logf("read %s (%d bytes)", ref, len(v.Value))
}

func TestRealCloudAWSSecretsManager(t *testing.T) {
	ref := cloudSecret(t, "GRAFT_CLOUD_AWS_SECRET")
	src, err := gaws.New(context.Background(), gaws.Config{})
	if err != nil {
		t.Fatal(err)
	}
	checkRealSecret(t, src, ref)
}

func TestRealCloudGCPSecretManager(t *testing.T) {
	ref := cloudSecret(t, "GRAFT_CLOUD_GCP_SECRET")
	src, err := ggcp.New(context.Background(), ggcp.Config{Project: os.Getenv("GRAFT_CLOUD_GCP_PROJECT")})
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	checkRealSecret(t, src, ref)
}

func TestRealCloudAzureKeyVault(t *testing.T) {
	ref := cloudSecret(t, "GRAFT_CLOUD_AZURE_SECRET")
	src, err := gazure.New(gazure.Config{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkRealSecret(t, src, ref)
}
