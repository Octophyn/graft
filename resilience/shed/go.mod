module github.com/Octophyn/graft/resilience/shed

go 1.27.4

require (
	github.com/Octophyn/graft v0.0.0
	github.com/Octophyn/graft/resilience v0.0.0
	github.com/Octophyn/graft/web v0.0.0
)

replace (
	github.com/Octophyn/graft => ../../
	github.com/Octophyn/graft/resilience => ../
	github.com/Octophyn/graft/web => ../../web
)
