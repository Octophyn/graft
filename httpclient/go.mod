module github.com/Octophyn/graft/httpclient

go 1.27.4

require (
	github.com/Octophyn/graft v0.0.0
	github.com/Octophyn/graft/resilience v0.0.0
)

require go.yaml.in/yaml/v3 v3.0.5 // indirect

replace github.com/Octophyn/graft => ../

replace github.com/Octophyn/graft/resilience => ../resilience
