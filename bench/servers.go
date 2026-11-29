package bench

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/go-chi/chi/v5"
	"github.com/go-playground/validator/v10"
	"github.com/gofiber/fiber/v2"
	"github.com/labstack/echo/v4"

	"github.com/Octophyn/graft/web"
)

// Handler is a framework's http.Handler with its name.
type Handler struct {
	Name string
	H    http.Handler
}

// Handlers returns every net/http framework, serving the same endpoints.
func Handlers() []Handler {
	return []Handler{
		{"stdlib", Stdlib()}, {"chi", Chi()}, {"gin", Gin()}, {"echo", Echo()},
		{"graft", Graft(false)}, {"graft+defaults", Graft(true)},
	}
}

// ---- shared hand-written pieces (stdlib and chi)

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func problem(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, fail(code))
}

// envelope is the response shape every Graft answer has; the other
// frameworks write it too, so the comparison encodes the same bytes.
type envelope struct {
	Status    string `json:"status"`
	Msg       string `json:"msg"`
	Code      string `json:"code"`
	RequestID string `json:"request_id"`
	TraceID   string `json:"trace_id"`
	Data      any    `json:"data"`
}

func ok(v any) envelope         { return envelope{Status: "success", Code: "OK", Data: v} }
func fail(code string) envelope { return envelope{Status: "failure", Code: code} }

// emailish is the hand-written equivalent of an email check: something@something.tld.
func emailish(s string) bool {
	at := strings.IndexByte(s, '@')
	return at > 0 && at < len(s)-3 && strings.Contains(s[at:], ".") && !strings.ContainsAny(s, " \t")
}

func validOrder(b *OrderBody) bool {
	n := utf8.RuneCountInString(b.Name)
	return n >= 2 && n <= 50 && emailish(b.Email) && b.Qty >= 1 && b.Qty <= 100 && len(b.Tags) <= 5
}

type pathValue func(r *http.Request, name string) string

func handWritten(pv pathValue) (hello, param, typed, order http.HandlerFunc) {
	hello = func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, ok(Greeting{"hello"})) }
	param = func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.Atoi(pv(r, "id"))
		if err != nil || id < 1 {
			problem(w, 400, "INVALID_PARAMETER")
			return
		}
		writeJSON(w, 200, ok(User{ID: id, Name: "ada"}))
	}
	typed = func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.Atoi(pv(r, "id"))
		if err != nil || id < 1 {
			problem(w, 400, "INVALID_PARAMETER")
			return
		}
		limit := 20
		if s := r.URL.Query().Get("limit"); s != "" {
			if limit, err = strconv.Atoi(s); err != nil || limit < 1 || limit > 100 {
				problem(w, 400, "INVALID_PARAMETER")
				return
			}
		}
		trace := r.Header.Get("X-Trace")
		if len(trace) > 64 {
			problem(w, 400, "INVALID_PARAMETER")
			return
		}
		writeJSON(w, 200, ok(User{ID: id, Name: "ada", Limit: limit, Trace: trace}))
	}
	order = func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.Atoi(pv(r, "id"))
		if err != nil || id < 1 {
			problem(w, 400, "INVALID_PARAMETER")
			return
		}
		var b OrderBody
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil || json.Unmarshal(body, &b) != nil {
			problem(w, 400, "MALFORMED_JSON")
			return
		}
		if !validOrder(&b) {
			problem(w, 422, "VALIDATION_FAILED")
			return
		}
		writeJSON(w, 200, ok(OrderResult{UserID: id, Name: b.Name, Qty: b.Qty, Tags: len(b.Tags)}))
	}
	return
}

// Stdlib is net/http's ServeMux (Go 1.22 patterns).
func Stdlib() http.Handler {
	hello, param, typed, order := handWritten(func(r *http.Request, name string) string { return r.PathValue(name) })
	mux := http.NewServeMux()
	mux.HandleFunc("GET /hello", hello)
	mux.HandleFunc("GET /p/{id}", param)
	mux.HandleFunc("GET /users/{id}", typed)
	mux.HandleFunc("POST /users/{id}/orders", order)
	return mux
}

// Chi is go-chi/chi.
func Chi() http.Handler {
	hello, param, typed, order := handWritten(func(r *http.Request, name string) string { return chi.URLParam(r, name) })
	r := chi.NewRouter()
	r.Get("/hello", hello)
	r.Get("/p/{id}", param)
	r.Get("/users/{id}", typed)
	r.Post("/users/{id}/orders", order)
	return r
}

// Gin binds and validates with struct tags.
func Gin() http.Handler {
	gin.SetMode(gin.ReleaseMode)
	g := gin.New()
	g.GET("/hello", func(c *gin.Context) { c.JSON(200, ok(Greeting{"hello"})) })
	g.GET("/p/:id", func(c *gin.Context) {
		id, err := strconv.Atoi(c.Param("id"))
		if err != nil || id < 1 {
			c.JSON(400, fail("INVALID_PARAMETER"))
			return
		}
		c.JSON(200, ok(User{ID: id, Name: "ada"}))
	})
	g.GET("/users/:id", func(c *gin.Context) {
		id, err := strconv.Atoi(c.Param("id"))
		if err != nil || id < 1 {
			c.JSON(400, fail("INVALID_PARAMETER"))
			return
		}
		limit := 20
		if s := c.Query("limit"); s != "" {
			if limit, err = strconv.Atoi(s); err != nil || limit < 1 || limit > 100 {
				c.JSON(400, fail("INVALID_PARAMETER"))
				return
			}
		}
		trace := c.GetHeader("X-Trace")
		if len(trace) > 64 {
			c.JSON(400, fail("INVALID_PARAMETER"))
			return
		}
		c.JSON(200, ok(User{ID: id, Name: "ada", Limit: limit, Trace: trace}))
	})
	g.POST("/users/:id/orders", func(c *gin.Context) {
		id, err := strconv.Atoi(c.Param("id"))
		if err != nil || id < 1 {
			c.JSON(400, fail("INVALID_PARAMETER"))
			return
		}
		var b OrderBody
		if err := c.ShouldBindJSON(&b); err != nil {
			c.JSON(422, fail("VALIDATION_FAILED"))
			return
		}
		c.JSON(200, ok(OrderResult{UserID: id, Name: b.Name, Qty: b.Qty, Tags: len(b.Tags)}))
	})
	return g
}

type echoValidator struct{ v *validator.Validate }

func (e echoValidator) Validate(i any) error { return e.v.Struct(i) }

// Echo binds with Bind and validates with go-playground/validator.
func Echo() http.Handler {
	e := echo.New()
	e.HideBanner, e.HidePort = true, true
	e.Validator = echoValidator{validator.New()}
	bad := func(c echo.Context, status int, code string) error {
		return c.JSON(status, fail(code))
	}
	e.GET("/hello", func(c echo.Context) error { return c.JSON(200, ok(Greeting{"hello"})) })
	e.GET("/p/:id", func(c echo.Context) error {
		id, err := strconv.Atoi(c.Param("id"))
		if err != nil || id < 1 {
			return bad(c, 400, "INVALID_PARAMETER")
		}
		return c.JSON(200, ok(User{ID: id, Name: "ada"}))
	})
	e.GET("/users/:id", func(c echo.Context) error {
		id, err := strconv.Atoi(c.Param("id"))
		if err != nil || id < 1 {
			return bad(c, 400, "INVALID_PARAMETER")
		}
		limit := 20
		if s := c.QueryParam("limit"); s != "" {
			if limit, err = strconv.Atoi(s); err != nil || limit < 1 || limit > 100 {
				return bad(c, 400, "INVALID_PARAMETER")
			}
		}
		trace := c.Request().Header.Get("X-Trace")
		if len(trace) > 64 {
			return bad(c, 400, "INVALID_PARAMETER")
		}
		return c.JSON(200, ok(User{ID: id, Name: "ada", Limit: limit, Trace: trace}))
	})
	e.POST("/users/:id/orders", func(c echo.Context) error {
		id, err := strconv.Atoi(c.Param("id"))
		if err != nil || id < 1 {
			return bad(c, 400, "INVALID_PARAMETER")
		}
		var b OrderBody
		if err := c.Bind(&b); err != nil {
			return bad(c, 400, "MALFORMED_JSON")
		}
		if err := c.Validate(&b); err != nil {
			return bad(c, 422, "VALIDATION_FAILED")
		}
		return c.JSON(200, ok(OrderResult{UserID: id, Name: b.Name, Qty: b.Qty, Tags: len(b.Tags)}))
	})
	return e
}

// Graft uses typed endpoints and the code graft generate wrote for them. With
// defaults, the router also runs the production middleware (request id,
// recovery, secure headers, body limit); the others run none.
func Graft(defaults bool) http.Handler {
	r := web.NewRouter()
	if defaults {
		r.Use(web.RequestID(), web.Tracing(), web.Recover(slog.New(slog.NewTextHandler(io.Discard, nil))), web.SecureHeaders(), web.BodyLimit(1<<20))
	}
	web.Get(r, "/hello", web.Endpoint[web.Empty, Greeting]{Name: "hello",
		Run: func(context.Context, web.Empty) (Greeting, error) { return Greeting{"hello"}, nil }})
	web.Get(r, "/p/{id}", web.Endpoint[UserReq, User]{Name: "param",
		Run: func(_ context.Context, in UserReq) (User, error) { return User{ID: in.ID.Value, Name: "ada"}, nil }})
	web.Get(r, "/users/{id}", web.Endpoint[TypedReq, User]{Name: "typed",
		Run: func(_ context.Context, in TypedReq) (User, error) {
			return User{ID: in.ID.Value, Name: "ada", Limit: in.Limit.Value, Trace: in.Trace.Value}, nil
		}})
	web.Post(r, "/users/{id}/orders", web.Endpoint[OrderReq, OrderResult]{Name: "order", Status: 200,
		Run: func(_ context.Context, in OrderReq) (OrderResult, error) {
			b := in.Body.Value
			return OrderResult{UserID: in.ID.Value, Name: b.Name, Qty: b.Qty, Tags: len(b.Tags)}, nil
		}})
	return r.Handler()
}

// Fiber runs on fasthttp, not net/http, so it is only in the end-to-end runs.
func Fiber() *fiber.App {
	app := fiber.New(fiber.Config{DisableStartupMessage: true})
	val := validator.New()
	bad := func(c *fiber.Ctx, status int, code string) error {
		return c.Status(status).JSON(fail(code))
	}
	app.Get("/hello", func(c *fiber.Ctx) error { return c.JSON(ok(Greeting{"hello"})) })
	app.Get("/p/:id", func(c *fiber.Ctx) error {
		id, err := strconv.Atoi(c.Params("id"))
		if err != nil || id < 1 {
			return bad(c, 400, "INVALID_PARAMETER")
		}
		return c.JSON(ok(User{ID: id, Name: "ada"}))
	})
	app.Get("/users/:id", func(c *fiber.Ctx) error {
		id, err := strconv.Atoi(c.Params("id"))
		if err != nil || id < 1 {
			return bad(c, 400, "INVALID_PARAMETER")
		}
		limit := 20
		if s := c.Query("limit"); s != "" {
			if limit, err = strconv.Atoi(s); err != nil || limit < 1 || limit > 100 {
				return bad(c, 400, "INVALID_PARAMETER")
			}
		}
		trace := c.Get("X-Trace")
		if len(trace) > 64 {
			return bad(c, 400, "INVALID_PARAMETER")
		}
		return c.JSON(ok(User{ID: id, Name: "ada", Limit: limit, Trace: trace}))
	})
	app.Post("/users/:id/orders", func(c *fiber.Ctx) error {
		id, err := strconv.Atoi(c.Params("id"))
		if err != nil || id < 1 {
			return bad(c, 400, "INVALID_PARAMETER")
		}
		var b OrderBody
		if err := c.BodyParser(&b); err != nil {
			return bad(c, 400, "MALFORMED_JSON")
		}
		if err := val.Struct(&b); err != nil {
			return bad(c, 422, "VALIDATION_FAILED")
		}
		return c.JSON(ok(OrderResult{UserID: id, Name: b.Name, Qty: b.Qty, Tags: len(b.Tags)}))
	})
	return app
}
