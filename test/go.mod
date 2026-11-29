module github.com/Octophyn/graft/test

go 1.27.4

require (
	github.com/Octophyn/graft v0.0.0
	github.com/Octophyn/graft/web v0.0.0
)

replace (
	github.com/Octophyn/graft => ../
	github.com/Octophyn/graft/web => ../web
)
