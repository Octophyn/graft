module github.com/Octophyn/graft/messaging/kafka

go 1.27.4

require (
	github.com/Octophyn/graft/messaging v0.0.0
	github.com/twmb/franz-go v1.22.2
	github.com/twmb/franz-go/pkg/kadm v1.18.0
	github.com/twmb/franz-go/pkg/kfake v0.0.0-20261022190701-123ec885bc97
	github.com/twmb/franz-go/pkg/kmsg v1.15.0
)

require (
	github.com/Octophyn/graft v0.0.0 // indirect
	github.com/klauspost/compress v1.20.3 // indirect
	github.com/pierrec/lz4/v4 v4.1.33 // indirect
	go.yaml.in/yaml/v3 v3.0.5 // indirect
	golang.org/x/crypto v0.51.0 // indirect
)

replace (
	github.com/Octophyn/graft => ../../
	github.com/Octophyn/graft/messaging => ../
)
