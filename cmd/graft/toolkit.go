package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// ---- graft secret new

const secretUsage = `graft secret new [--bytes 32] [--format base64url|base64|hex]
  Print a random secret (crypto/rand) for a signing key, session secret or
  token: security.jwt.secret, server.docs.secure.session_secret, actuator.token.
  Put it in the environment or a secret store, not in a configuration file.`

func cmdSecret(args []string) error {
	if len(args) == 0 || args[0] != "new" {
		return fmt.Errorf("usage: %s", secretUsage)
	}
	pos, flags, err := parseArgs(args[1:], "bytes", "format")
	if err != nil || len(pos) > 0 {
		return fmt.Errorf("usage: %s", secretUsage)
	}
	n := 32
	if v := flags["bytes"]; v != "" {
		if n, err = strconv.Atoi(v); err != nil || n < 16 || n > 1024 {
			return fmt.Errorf("--bytes wants a number from 16 to 1024")
		}
	}
	s, err := newSecret(n, flags["format"])
	if err != nil {
		return err
	}
	fmt.Println(s)
	return nil
}

func newSecret(n int, format string) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	switch format {
	case "", "base64url":
		return base64.RawURLEncoding.EncodeToString(b), nil
	case "base64":
		return base64.StdEncoding.EncodeToString(b), nil
	case "hex":
		return hex.EncodeToString(b), nil
	}
	return "", fmt.Errorf("--format is base64url, base64 or hex")
}

// ---- graft password hash|verify

const passwordUsage = `graft password hash | graft password verify <hash>
  hash prints a PBKDF2-SHA256 hash of a password read from standard input, in
  the format of security.DefaultHasher (600,000 iterations, 16-byte salt), so
  it can seed a user table or a configuration entry. verify checks a password
  read from standard input against such a hash (exit 1 when it does not match).
  bcrypt and argon2id hashes come from the passwordx module in your code.`

func cmdPassword(args []string) error {
	if len(args) == 0 || (args[0] != "hash" && args[0] != "verify") ||
		(args[0] == "hash" && len(args) != 1) || (args[0] == "verify" && len(args) != 2) {
		return fmt.Errorf("usage: %s", passwordUsage)
	}
	pw, err := readPassword("Password")
	if err != nil {
		return err
	}
	if args[0] == "hash" {
		h, err := hashPassword(pw)
		if err != nil {
			return err
		}
		fmt.Println(h)
		return nil
	}
	ok, err := verifyPassword(pw, args[1])
	if err != nil {
		return err
	}
	if !ok {
		fmt.Println("no match")
		return exitError(1)
	}
	fmt.Println("match")
	return nil
}

// readPassword reads one line from standard input (pipe it in to keep it off
// the screen and out of the shell history).
func readPassword(prompt string) (string, error) {
	if st, err := os.Stdin.Stat(); err == nil && st.Mode()&os.ModeCharDevice != 0 {
		fmt.Fprintf(os.Stderr, "%s (typed text is shown; pipe it in to avoid that): ", prompt)
	}
	pw, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && pw == "" {
		return "", fmt.Errorf("no password on standard input")
	}
	pw = strings.TrimRight(pw, "\r\n")
	if len(pw) < 8 {
		return "", fmt.Errorf("the password must be at least 8 characters")
	}
	return pw, nil
}

const pbkdf2Prefix = "$pbkdf2-sha256$"

// hashPassword is security.DefaultHasher.Hash, which the CLI cannot import
// (the security module is not a dependency of the core); a test pins the format.
func hashPassword(pw string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	const iterations = 600_000
	key, err := pbkdf2.Key(sha256.New, pw, salt, iterations, 32)
	if err != nil {
		return "", err
	}
	enc := base64.RawStdEncoding
	return pbkdf2Prefix + "i=" + strconv.Itoa(iterations) + "$" + enc.EncodeToString(salt) + "$" + enc.EncodeToString(key), nil
}

func verifyPassword(pw, stored string) (bool, error) {
	parts := strings.Split(strings.TrimPrefix(stored, pbkdf2Prefix), "$")
	if !strings.HasPrefix(stored, pbkdf2Prefix) || len(parts) != 3 || !strings.HasPrefix(parts[0], "i=") {
		return false, fmt.Errorf("not a PBKDF2-SHA256 hash (graft password verifies only those)")
	}
	iter, err := strconv.Atoi(parts[0][2:])
	if err != nil || iter < 1 || iter > 10_000_000 {
		return false, fmt.Errorf("bad iteration count in the hash")
	}
	enc := base64.RawStdEncoding
	salt, err1 := enc.DecodeString(parts[1])
	want, err2 := enc.DecodeString(parts[2])
	if err1 != nil || err2 != nil || len(want) == 0 || len(want) > 256 {
		return false, fmt.Errorf("malformed hash")
	}
	got, err := pbkdf2.Key(sha256.New, pw, salt, iter, len(want))
	if err != nil {
		return false, err
	}
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}

// ---- graft call

const callUsage = `graft call <METHOD> <path> [--url http://localhost:8080] [--data json|@file|-]
           [-H "Name: value"]... [--token t] [--timeout 30s] [--raw]
  Send one HTTP request to a running application and print the response
  (JSON indented, unless --raw). --token sends "Authorization: Bearer t"
  (default $GRAFT_TOKEN). Exits 1 on a 4xx or 5xx answer. For gRPC use grpcurl:
  Graft serves gRPC reflection in dev.`

func cmdCall(args []string) error {
	var pos, headers []string
	flags := map[string]string{}
	raw := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--raw":
			raw = true
		case a == "-H" || a == "--header":
			if i+1 >= len(args) {
				return fmt.Errorf("%s needs a value", a)
			}
			i++
			headers = append(headers, args[i])
		case strings.HasPrefix(a, "--"):
			key, val, has := strings.Cut(a[2:], "=")
			switch key {
			case "url", "data", "token", "timeout":
			default:
				return fmt.Errorf("unknown flag --%s\n%s", key, callUsage)
			}
			if !has {
				if i+1 >= len(args) {
					return fmt.Errorf("--%s needs a value", key)
				}
				i++
				val = args[i]
			}
			flags[key] = val
		default:
			pos = append(pos, a)
		}
	}
	if len(pos) != 2 {
		return fmt.Errorf("usage: %s", callUsage)
	}
	method, path := strings.ToUpper(pos[0]), pos[1]
	base := flags["url"]
	if base == "" {
		base = "http://localhost:8080"
	}
	timeout := 30 * time.Second
	if v := flags["timeout"]; v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return fmt.Errorf("--timeout wants a duration such as 10s")
		}
		timeout = d
	}
	var body io.Reader
	contentType := ""
	if d, ok := flags["data"]; ok {
		var data []byte
		var err error
		switch {
		case d == "-":
			data, err = io.ReadAll(os.Stdin)
		case strings.HasPrefix(d, "@"):
			data, err = os.ReadFile(d[1:])
		default:
			data = []byte(d)
		}
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
		if json.Valid(data) {
			contentType = "application/json"
		}
	}
	u, err := url.Parse(base)
	if err != nil {
		return fmt.Errorf("--url: %w", err)
	}
	ref, err := url.Parse(path)
	if err != nil {
		return fmt.Errorf("path: %w", err)
	}
	if !strings.HasPrefix(ref.Path, "/") && ref.Host == "" {
		ref.Path = "/" + ref.Path
	}
	target := u.ResolveReference(ref).String()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	token := flags["token"]
	if token == "" {
		token = os.Getenv("GRAFT_TOKEN")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for _, h := range headers {
		k, v, ok := strings.Cut(h, ":")
		if !ok {
			return fmt.Errorf("header %q is not \"Name: value\"", h)
		}
		req.Header.Set(strings.TrimSpace(k), strings.TrimSpace(v))
	}
	start := time.Now()
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	out, err := io.ReadAll(io.LimitReader(res.Body, 64<<20))
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "%s %s -> %s (%s)\n", method, target, res.Status, time.Since(start).Round(time.Millisecond))
	if !raw && json.Valid(out) {
		var buf bytes.Buffer
		if json.Indent(&buf, out, "", "  ") == nil {
			out = buf.Bytes()
		}
	}
	os.Stdout.Write(out)
	if len(out) > 0 && out[len(out)-1] != '\n' {
		fmt.Println()
	}
	if res.StatusCode >= 400 {
		return exitError(1)
	}
	return nil
}
