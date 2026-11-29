module github.com/Octophyn/graft/rpc

go 1.27.4

require (
	github.com/Octophyn/graft v0.0.0
	github.com/Octophyn/graft/resilience v0.0.0
	github.com/Octophyn/graft/web v0.0.0
	google.golang.org/genproto/googleapis/rpc v0.0.0-20260526163538-3dc84a4a5aaa
	google.golang.org/grpc v1.83.2
	google.golang.org/protobuf v1.36.12
)

require (
	go.yaml.in/yaml/v3 v3.0.5 // indirect
	golang.org/x/net v0.58.0 // indirect
	golang.org/x/sys v0.47.0 // indirect
	golang.org/x/text v0.41.0 // indirect
)

replace (
	github.com/Octophyn/graft => ../
	github.com/Octophyn/graft/resilience => ../resilience
	github.com/Octophyn/graft/web => ../web
)
