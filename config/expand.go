package config

import (
	"fmt"
	"strings"
)

// expand resolves ${NAME} and ${NAME:default} placeholders in a string value
// read from a config file. NAME is looked up with env; when it is unset the
// default (everything after the first colon) is used. "$${" is an escape and
// yields a literal "${".
//
// ok is false when some placeholder has neither an env value nor a default;
// the caller then treats the key as absent from that file, so lookup falls
// through to lower layers and the struct default. Strings without a
// placeholder are returned unchanged with ok true.
//
// ${scheme://ref} is a secret reference (see SecretSource), resolved with
// secret; refs lists the ones used. A secret that cannot be resolved is an
// error, never a fall-through: a missing production secret must not quietly
// become a value from a lower layer.
func expand(s string, env func(string) (string, bool), secret func(string) (string, error)) (out string, ok bool, refs []string, err error) {
	if !strings.Contains(s, "${") {
		return s, true, nil, nil
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		if strings.HasPrefix(s[i:], "$${") { // escape
			b.WriteString("${")
			i += 3
			continue
		}
		if strings.HasPrefix(s[i:], "${") {
			if end := strings.IndexByte(s[i+2:], '}'); end >= 0 && secretRef(s[i+2:i+2+end]) {
				body := s[i+2 : i+2+end]
				if secret == nil {
					return "", false, nil, fmt.Errorf("secret references (%s) are not supported here", body)
				}
				v, err := secret(body)
				if err != nil {
					return "", false, nil, err
				}
				b.WriteString(v)
				refs = append(refs, body)
				i += 2 + end + 1
				continue
			}
			if end := strings.IndexByte(s[i+2:], '}'); end >= 0 {
				name, def, hasDef := strings.Cut(s[i+2:i+2+end], ":")
				name = strings.TrimSpace(name)
				if validEnvName(name) {
					if v, found := env(name); found {
						b.WriteString(v)
					} else if hasDef {
						b.WriteString(def)
					} else {
						return "", false, nil, nil
					}
					i += 2 + end + 1
					continue
				}
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String(), true, refs, nil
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
