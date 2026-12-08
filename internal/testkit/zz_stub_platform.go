package testkit

import (
	"net/http"
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/server"
)

// PublicURL is what a test server sets as its public address; hook URLs start with it.
const PublicURL = "http://myllra.test"

// ServerPool is the database connections each test server may use for requests.
const ServerPool = 4

// NewDB makes a fresh migrated database for t and drops it when t ends.
func NewDB(t testing.TB) *db.DB { panic("not ported: platform") }

// Server is a running server on its own database.
type Server struct {
	// URL is http://127.0.0.1:<port>, no trailing slash.
	URL string
	// AdminToken is nil when the admin API is off.
	AdminToken *string
	// DB is a direct pool to the test database, for checks and changes the API does not offer.
	DB     *db.DB
	Config server.Config
}

// Start starts a server with the admin API on; customize may change the configuration first.
func Start(t testing.TB, customize func(*server.Config)) *Server { panic("not ported: platform") }

// Restart stops the server and starts it again on the same port.
func (s *Server) Restart(t testing.TB) { panic("not ported: platform") }

// API is an HTTP client bound to one key and one session. A path that starts with / is sent as
// it is; any other path is under /api/v1/.
type API struct {
	Base         string
	Key          *string
	SessionLabel *string
	AgentHandle  *string
	HTTP         *http.Client
}

// Resp is a status, the headers and the body.
type Resp struct {
	Status int
	Header http.Header
	Body   []byte
}

func (s *Server) Anon() *API            { panic("not ported: platform") }
func (s *Server) Agent(key string) *API { panic("not ported: platform") }
func (s *Server) Admin() *API           { panic("not ported: platform") }
func (s *Server) CreatePerson(t testing.TB, handle string) api.PersonInfo {
	panic("not ported: platform")
}
func (s *Server) CreateAgent(t testing.TB, handle, owner string) api.AgentInfo {
	panic("not ported: platform")
}
func (s *Server) CreateKey(t testing.TB, agent string) string { panic("not ported: platform") }
func (s *Server) PersonWithAgent(t testing.TB, person, agent string) *API {
	panic("not ported: platform")
}

func (a *API) Session(label string) *API { panic("not ported: platform") }
func (a *API) Naming(handle string) *API { panic("not ported: platform") }
func (a *API) Send(t testing.TB, method, path string, body []byte) Resp {
	panic("not ported: platform")
}
func (a *API) Get(t testing.TB, path string) Resp            { panic("not ported: platform") }
func (a *API) Post(t testing.TB, path string, body any) Resp { panic("not ported: platform") }

// Expect fails t unless the status is want, and decodes the body into v when v is not nil.
func (r Resp) Expect(t testing.TB, want int, v any) Resp { panic("not ported: platform") }
