module github.com/Octophyn/graft/security/passwordx

go 1.27.4

require (
	github.com/Octophyn/graft/security v0.0.0
	golang.org/x/crypto v0.51.0
)

require (
	github.com/Octophyn/graft v0.0.0 // indirect
	github.com/Octophyn/graft/web v0.0.0 // indirect
	go.yaml.in/yaml/v3 v3.0.5 // indirect
	golang.org/x/sys v0.44.0 // indirect
)

replace (
	github.com/Octophyn/graft => ../../
	github.com/Octophyn/graft/security => ../
	github.com/Octophyn/graft/web => ../../web
)
