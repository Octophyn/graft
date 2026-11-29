// Command minimal is the smallest useful Graft service: the web server, the
// operations endpoints and one typed endpoint. It exists to measure the idle
// memory of a minimal service (plan §13: under 20 MB RSS).
package main

import (
	"context"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/actuator"
	"github.com/Octophyn/graft/web"
)

type hello struct {
	Message string `json:"message"`
}

func main() {
	graft.Run(
		graft.Name("minimal"),
		graft.Profile("prod"),
		web.Module(),
		actuator.Module(),
		graft.NewModule("hello", graft.Invoke(func(r *web.Router) {
			web.Get(r, "/hello", web.Endpoint[web.Empty, hello]{Name: "hello",
				Run: func(context.Context, web.Empty) (hello, error) { return hello{"hello"}, nil }})
		})),
	)
}
