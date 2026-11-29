package e2e

// A typed CRUD resource.
//
// Request types are structs of typed wrappers (web.Path, web.Query, web.Body).
// Rules, docs and examples are typed declarations in Fields() methods, so a
// type declares them once and every endpoint that uses it shares them.

import (
	"context"
	"sync"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/web"
)

var (
	ErrUserNotFound = errs.NotFound("USER_NOT_FOUND", "user not found")
	ErrEmailTaken   = errs.Conflict("EMAIL_TAKEN", "email already registered")
)

// User is the public representation of an account.
type User struct {
	ID    int    `json:"id"`
	Name  string `json:"name"`
	Email string `json:"email"`
}

func (u *User) Fields() []web.Decl {
	return []web.Decl{
		web.Field(&u.ID).Example(1),
		web.Field(&u.Name).Doc("Display name").Example("Ada Lovelace"),
		web.Field(&u.Email).Doc("Unique, lowercase").Example("ada@example.com"),
	}
}

type GetUserReq struct{ ID web.Path[int] }

func (r *GetUserReq) Fields() []web.Decl {
	return []web.Decl{web.PathParam(&r.ID).Min(1).Doc("Numeric user id").Example(1)}
}

type ListUsersReq struct {
	Limit web.Query[int]
	Q     web.Query[string]
}

func (r *ListUsersReq) Fields() []web.Decl {
	return []web.Decl{
		web.QueryParam(&r.Limit).Default(10).Range(1, 100).Doc("Page size"),
		web.QueryParam(&r.Q).Doc("Filter by name (not implemented yet)"),
	}
}

type CreateUserBody struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

func (b *CreateUserBody) Fields() []web.Decl {
	return []web.Decl{
		web.Field(&b.Name).Required().MinLen(2).MaxLen(50).Doc("Display name").Example("Ada Lovelace"),
		web.Field(&b.Email).Required().Email().Doc("Must be unique").Example("ada@example.com"),
	}
}

type CreateUserReq struct{ Body web.Body[CreateUserBody] }

type UserStore struct {
	mu    sync.Mutex
	next  int
	users map[int]User
}

func NewUserStore() *UserStore { return &UserStore{next: 1, users: map[int]User{}} }

// UserHandlers holds the user endpoints' logic; UsersModule only declares routes.
type UserHandlers struct{ s *UserStore }

func NewUserHandlers(s *UserStore) *UserHandlers { return &UserHandlers{s: s} }

func (h *UserHandlers) Get(_ context.Context, in GetUserReq) (User, error) {
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	u, ok := h.s.users[in.ID.Value]
	if !ok {
		return User{}, ErrUserNotFound.With("id", in.ID.Value)
	}
	return u, nil
}

func (h *UserHandlers) List(_ context.Context, in ListUsersReq) ([]User, error) {
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	out := make([]User, 0, in.Limit.Value)
	for id := 1; id < h.s.next && len(out) < in.Limit.Value; id++ {
		if u, ok := h.s.users[id]; ok {
			out = append(out, u)
		}
	}
	return out, nil
}

func (h *UserHandlers) Create(_ context.Context, in CreateUserReq) (User, error) {
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	for _, e := range h.s.users {
		if e.Email == in.Body.Value.Email {
			return User{}, ErrEmailTaken.With("email", in.Body.Value.Email)
		}
	}
	u := User{ID: h.s.next, Name: in.Body.Value.Name, Email: in.Body.Value.Email}
	h.s.users[u.ID] = u
	h.s.next++
	return u, nil
}

func (h *UserHandlers) Delete(_ context.Context, in GetUserReq) (web.Empty, error) {
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	if _, ok := h.s.users[in.ID.Value]; !ok {
		return web.Empty{}, ErrUserNotFound.With("id", in.ID.Value)
	}
	delete(h.s.users, in.ID.Value)
	return web.Empty{}, nil
}

func UsersModule() graft.Module {
	return graft.NewModule("users",
		graft.Provide(NewUserStore, NewUserHandlers),
		web.Routes("/api/v1", func(api *web.Router, h *UserHandlers) {
			web.Get(api, "/users/{id}", web.Handle(h.Get,
				web.Name("get"),
				web.Summary("Fetch a user"),
				web.Fails(ErrUserNotFound)))
			web.Get(api, "/users", web.Handle(h.List,
				web.Name("list"), web.Summary("List users")))
			web.Post(api, "/users", web.Handle(h.Create,
				web.Name("create"), web.Summary("Create a user"),
				web.Status(201), web.Timeout(2*time.Second), web.Fails(ErrEmailTaken)))
			web.Delete(api, "/users/{id}", web.Handle(h.Delete,
				web.Name("delete"), web.Summary("Delete a user"),
				web.Fails(ErrUserNotFound), web.Auth(web.Scopes("users:write")), web.Idempotent()))
		}, web.GroupName("users"), web.GroupTags("users")),
	)
}
