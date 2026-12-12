package sqs

import (
	"context"
	"log/slog"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/messaging"
)

// Config is the "messaging.sqs" configuration section. The region and
// credentials come from the environment the application runs in (AWS_REGION,
// an IAM role through the instance or task metadata, a web identity token);
// no access key belongs in configuration.
//
//	messaging:
//	  driver: sqs
//	  sqs:
//	    region: eu-west-1
//	    prefix: shop-
//	    sns_kms_key_id: alias/shop-events   # default alias/aws/sns
type Config struct {
	// Region is the AWS region; empty uses the default AWS configuration
	// (AWS_REGION, the shared config file).
	Region string
	// Endpoint overrides the SNS and SQS endpoints (VPC interface endpoints,
	// or an emulator in tests).
	Endpoint string
	// AssumeRoleARN, when set, is assumed (through STS) with the default
	// credentials: topics and queues in another account.
	AssumeRoleARN string `config:"assume_role_arn"`
	// ExternalID is passed when assuming assume_role_arn, if the role requires
	// one.
	ExternalID        string        `config:"external_id"`
	Prefix            string        `default:"graft-" validate:"max=40"`
	VisibilityTimeout time.Duration `config:"visibility_timeout" default:"30s" validate:"min=1s,max=12h"`
	WaitTime          time.Duration `config:"wait_time" default:"10s" validate:"min=0s,max=20s"`
	SNSKMSKeyID       string        `config:"sns_kms_key_id" default:"alias/aws/sns"`
	SQSKMSKeyID       string        `config:"sqs_kms_key_id"`
}

// FromConfig builds the broker from the "messaging.sqs" section. Pass it to
// messaging.WithBrokerFunc.
func FromConfig(c *config.Config, log *slog.Logger) (messaging.Broker, error) {
	return FromSection(c, "messaging.sqs", log)
}

// FromSection builds the broker from any configuration section shaped like Config.
func FromSection(c *config.Config, section string, log *slog.Logger) (messaging.Broker, error) {
	o, err := OptionsFromSection(c, section, log)
	if err != nil {
		return nil, err
	}
	return New(o)
}

// OptionsFromSection reads a configuration section shaped like Config into
// Options, loading the SDK's default configuration, without calling AWS.
func OptionsFromSection(c *config.Config, section string, log *slog.Logger) (Options, error) {
	cfg, err := config.Bind[Config](c, section)
	if err != nil {
		return Options{}, err
	}
	var opts []func(*awsconfig.LoadOptions) error
	if cfg.Region != "" {
		opts = append(opts, awsconfig.WithRegion(cfg.Region))
	}
	ac, err := awsconfig.LoadDefaultConfig(context.Background(), opts...)
	if err != nil {
		return Options{}, err
	}
	if cfg.AssumeRoleARN != "" {
		provider := stscreds.NewAssumeRoleProvider(sts.NewFromConfig(ac), cfg.AssumeRoleARN, func(o *stscreds.AssumeRoleOptions) {
			o.RoleSessionName = "graft-messaging"
			if cfg.ExternalID != "" {
				o.ExternalID = aws.String(cfg.ExternalID)
			}
		})
		ac.Credentials = aws.NewCredentialsCache(provider)
	}
	return Options{AWS: ac, Endpoint: cfg.Endpoint, Prefix: cfg.Prefix, VisibilityTimeout: cfg.VisibilityTimeout,
		WaitTime: cfg.WaitTime, SNSKMSKeyID: cfg.SNSKMSKeyID, SQSKMSKeyID: cfg.SQSKMSKeyID, Logger: log}, nil
}
