package config

import "strings"

// expand resolves ${NAME} and ${NAME:default} placeholders in a string value
// read from a config file. NAME is looked up with env; when it is unset the
// default (everything after the first colon) is used. "$${" is an escape and
// yields a literal "${".
//
// ok is false when some placeholder has neither an env value nor a default;
// the caller then treats the key as absent from that file, so lookup falls
// through to lower layers and the struct default. Strings without a
// placeholder are returned unchanged with ok true.
func expand(s string, env func(string) (string, bool)) (out string, ok bool) {
	if !strings.Contains(s, "${") {
		return s, true
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		if strings.HasPrefix(s[i:], "$${") { // escape
			b.WriteString("${")
			i += 3
			continue
		}
		if strings.HasPrefix(s[i:], "${") {
			if end := strings.IndexByte(s[i+2:], '}'); end >= 0 {
				name, def, hasDef := strings.Cut(s[i+2:i+2+end], ":")
				name = strings.TrimSpace(name)
				if validEnvName(name) {
					if v, found := env(name); found {
						b.WriteString(v)
					} else if hasDef {
						b.WriteString(def)
					} else {
						return "", false
					}
					i += 2 + end + 1
					continue
				}
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String(), true
}

func validEnvName(n string) bool {
	if n == "" {
		return false
	}
	for i := 0; i < len(n); i++ {
		c := n[i]
		if c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || i > 0 && c >= '0' && c <= '9' {
			continue
		}
		return false
	}
	return true
}
