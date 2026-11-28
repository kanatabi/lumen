package finance

import "github.com/kanatabi/lumen/internal/identity"

// Service is the finance module's decision layer. The store owns SQL, the
// service owns rules (period math, copy policy, roles, ledger invariants),
// and the HTTP door owns only the wire grammar — the tasks module's layering,
// unchanged.
//
// people is the identity seam: member names and invite search ride the
// admin plane's token-gated door (LUMEN_IDENTITY_TOKEN). It is nil in the
// M0 boot tests; no M0 surface resolves a name.
type Service struct {
	store  *Store
	people identity.Directory
}

// NewService wires the module. A nil store is legal only for registration
// and metadata reads; the workspace methods return ErrUnavailable until the
// real pool is present (the composition root always passes one on cms).
func NewService(store *Store, people identity.Directory) *Service {
	return &Service{store: store, people: people}
}

// Meta is the API root's capability reply: the portal uses it to confirm
// the mounted version before it offers the workspace UI. It performs no
// database work.
func (s *Service) Meta() Meta {
	return Meta{
		App:             "finance",
		APIVersion:      APIVersion,
		DefaultCurrency: DefaultCurrency,
	}
}
