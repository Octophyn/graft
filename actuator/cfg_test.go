package actuator

import "github.com/Octophyn/graft/config"

func configFromMap(m map[string]any) *config.Config { return config.FromMap(m) }
