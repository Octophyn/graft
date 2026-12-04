// Package aws resolves ${awssm://...} secret references against AWS Secrets
// Manager.
//
//	graft.Run(graft.Name("shop"), aws.Module(), db.Module(), ...)
//
//	database:
//	  dsn: ${awssm://prod/shop/db#dsn}
//	security:
//	  jwt:
//	    secret: ${awssm://arn:aws:secretsmanager:eu-west-1:123456789012:secret:shop-jwt-AbCdEf}
//
// A reference is the secret's name or ARN, optionally ?version_stage=AWSPREVIOUS
// or ?version_id=..., then #field to pick one key of a JSON secret (the form
// the Secrets Manager console stores key/value secrets in). The application
// authenticates with the AWS SDK's default credential chain (an IAM role for
// the instance, task or service account, or the environment); credentials are
// never configuration values. Grant it secretsmanager:GetSecretValue on the
// secrets it reads, and kms:Decrypt on their key if it is a customer-managed one.
package aws

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
)

// Config is the "secrets.aws" configuration section. Every key is optional:
// the region and credentials come from the environment the application runs
// in (AWS_REGION, the instance or task metadata, a web identity token).
//
//	secrets:
//	  aws:
//	    region: eu-west-1
//	    assume_role_arn: arn:aws:iam::123456789012:role/shop-secrets   # another account's secrets
type Config struct {
	// Region overrides the SDK's region (AWS_REGION, the shared config).
	Region string
	// Endpoint overrides the Secrets Manager endpoint: a VPC interface
	// endpoint, or an emulator in tests.
	Endpoint string
	// AssumeRoleARN, when set, is assumed (through STS) with the default
	// credentials, and secrets are read with the role's.
	AssumeRoleARN string `config:"assume_role_arn"`
	// ExternalID is passed when assuming the role, if the role requires one.
	ExternalID string `config:"external_id"`
}

// Source fetches secrets from Secrets Manager. It implements config.SecretSource.
type Source struct {
	client *secretsmanager.Client
}

// New builds the client from cfg and the SDK's default configuration.
func New(ctx context.Context, cfg Config) (*Source, error) {
	var opts []func(*awsconfig.LoadOptions) error
	if cfg.Region != "" {
		opts = append(opts, awsconfig.WithRegion(cfg.Region))
	}
	ac, err := awsconfig.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("aws: loading the SDK configuration: %w", err)
	}
	if cfg.AssumeRoleARN != "" {
		provider := stscreds.NewAssumeRoleProvider(sts.NewFromConfig(ac), cfg.AssumeRoleARN, func(o *stscreds.AssumeRoleOptions) {
			o.RoleSessionName = "graft-secrets"
			if cfg.ExternalID != "" {
				o.ExternalID = awssdk.String(cfg.ExternalID)
			}
		})
		ac.Credentials = awssdk.NewCredentialsCache(provider)
	}
	if ac.Region == "" {
		return nil, errors.New("aws: no region: set secrets.aws.region or AWS_REGION")
	}
	client := secretsmanager.NewFromConfig(ac, func(o *secretsmanager.Options) {
		if cfg.Endpoint != "" {
			o.BaseEndpoint = awssdk.String(cfg.Endpoint)
		}
	})
	return &Source{client: client}, nil
}

// Fetch implements config.SecretSource.
func (s *Source) Fetch(ctx context.Context, ref string) (config.SecretValue, error) {
	id, query, _ := strings.Cut(ref, "?")
	if id == "" {
		return config.SecretValue{}, &config.PermanentSecretError{Err: errors.New("aws: empty secret name")}
	}
	in := &secretsmanager.GetSecretValueInput{SecretId: awssdk.String(id)}
	if query != "" {
		q, err := url.ParseQuery(query)
		if err != nil {
			return config.SecretValue{}, &config.PermanentSecretError{Err: fmt.Errorf("aws: %s: %w", id, err)}
		}
		for k := range q {
			if k != "version_id" && k != "version_stage" {
				return config.SecretValue{}, &config.PermanentSecretError{Err: fmt.Errorf("aws: %s: unknown option %q (version_id, version_stage)", id, k)}
			}
		}
		if v := q.Get("version_id"); v != "" {
			in.VersionId = awssdk.String(v)
		}
		if v := q.Get("version_stage"); v != "" {
			in.VersionStage = awssdk.String(v)
		}
	}
	out, err := s.client.GetSecretValue(ctx, in)
	if err != nil {
		return config.SecretValue{}, classify(id, err)
	}
	switch {
	case out.SecretString != nil:
		return config.SecretValue{Value: *out.SecretString}, nil
	case out.SecretBinary != nil:
		return config.SecretValue{Value: string(out.SecretBinary)}, nil
	}
	return config.SecretValue{}, &config.PermanentSecretError{Err: fmt.Errorf("aws: %s has no value", id)}
}

// classify marks the errors retrying cannot fix as permanent.
func classify(id string, err error) error {
	err = fmt.Errorf("aws: reading %s: %w", id, err)
	var api smithy.APIError
	if errors.As(err, &api) {
		switch api.ErrorCode() {
		case "ResourceNotFoundException", "AccessDeniedException", "InvalidRequestException",
			"InvalidParameterException", "DecryptionFailure", "UnrecognizedClientException", "ValidationException":
			return &config.PermanentSecretError{Err: err}
		}
	}
	return err
}

// Option configures Module.
type Option func(*options)

type options struct{ scheme, section string }

// Scheme and Section register a second Secrets Manager (another account or
// region): references ${<scheme>://...} resolve through the settings in section.
func Scheme(s string) Option { return func(o *options) { o.scheme = s } }

// Section sets the configuration section (default "secrets.aws").
func Section(s string) Option { return func(o *options) { o.section = s } }

// Module registers the awssm:// secret scheme, configured by the
// "secrets.aws" section (see Config).
func Module(opts ...Option) graft.Module {
	o := options{scheme: "awssm", section: "secrets.aws"}
	for _, opt := range opts {
		opt(&o)
	}
	return graft.NewModule("secrets/"+o.scheme, graft.SecretSource(o.scheme, func(c *config.Config, _ *slog.Logger) (config.SecretSource, error) {
		cfg, err := config.Bind[Config](c, o.section)
		if err != nil {
			return nil, err
		}
		return New(context.Background(), cfg)
	}))
}
