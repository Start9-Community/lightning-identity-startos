package store

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/Start9-Community/lightning-identity-startos/service/internal/amount"
)

var (
	bIdentities  = []byte("identities")   // id -> Identity
	bNames       = []byte("names")        // address (name@domain) -> id
	bConnections = []byte("connections")  // id -> Connection
	bConnByPK    = []byte("conn_by_pk")   // client pubkey -> connection id
	bInvoices    = []byte("invoices")     // payment hash -> Invoice
	bInvByIdent  = []byte("inv_by_ident") // identity id + 0x00 + inv(created unix nano) + hash -> ""
	bPendingZaps = []byte("pending_zaps") // payment hash -> ""
	bMeta        = []byte("meta")         // "meta" -> Meta
	bNWCRequests = []byte("nwc_requests") // request event id -> unix second until which it is remembered
)

// ErrNotFound is returned for a missing record.
var ErrNotFound = errors.New("not found")

// ErrNameTaken is returned when an identity name already exists.
var ErrNameTaken = errors.New("that name is already in use on this domain")

// Store wraps the bbolt database.
type Store struct {
	db *bolt.DB
}

// Open opens or creates the database file.
func Open(path string) (*Store, error) {
	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: 5 * time.Second})
	if err != nil {
		return nil, err
	}
	err = db.Update(func(tx *bolt.Tx) error {
		for _, b := range [][]byte{bIdentities, bNames, bConnections, bConnByPK, bInvoices, bInvByIdent, bPendingZaps, bMeta, bNWCRequests} {
			if _, err := tx.CreateBucketIfNotExists(b); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		db.Close()
		return nil, err
	}
	st := &Store{db: db}
	if err := st.ensurePaymentBuckets(); err != nil {
		db.Close()
		return nil, err
	}
	return st, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

func put(b *bolt.Bucket, key string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return b.Put([]byte(key), raw)
}

func get(b *bolt.Bucket, key string, v any) error {
	raw := b.Get([]byte(key))
	if raw == nil {
		return ErrNotFound
	}
	return json.Unmarshal(raw, v)
}

// ---- identities ----

// nameKey is an identity's key in the names bucket: its address. (Before
// identities had domains the key was the bare name, and it still is for one
// that has no domain yet; AssignDomain rewrites those.)
func nameKey(name, domain string) []byte {
	if domain == "" {
		return []byte(name)
	}
	return []byte(name + "@" + domain)
}

// PutIdentity inserts or updates an identity, keeping its address unique:
// the same name may exist on two domains, never twice on one.
func (s *Store) PutIdentity(id *Identity) error {
	id.Name = strings.ToLower(strings.TrimSpace(id.Name))
	id.Domain = strings.ToLower(strings.TrimSpace(id.Domain))
	return s.db.Update(func(tx *bolt.Tx) error {
		names := tx.Bucket(bNames)
		key := nameKey(id.Name, id.Domain)
		if owner := names.Get(key); owner != nil && string(owner) != id.ID {
			return ErrNameTaken
		}
		var old Identity
		if err := get(tx.Bucket(bIdentities), id.ID, &old); err == nil {
			if oldKey := nameKey(old.Name, old.Domain); !bytes.Equal(oldKey, key) {
				_ = names.Delete(oldKey)
			}
		}
		if err := names.Put(key, []byte(id.ID)); err != nil {
			return err
		}
		return put(tx.Bucket(bIdentities), id.ID, id)
	})
}

// GetIdentity fetches by id.
func (s *Store) GetIdentity(id string) (*Identity, error) {
	var out Identity
	err := s.db.View(func(tx *bolt.Tx) error { return get(tx.Bucket(bIdentities), id, &out) })
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// GetIdentityByAddress fetches the identity with this name on this domain.
func (s *Store) GetIdentityByAddress(name, domain string) (*Identity, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	domain = strings.ToLower(strings.TrimSpace(domain))
	var out Identity
	err := s.db.View(func(tx *bolt.Tx) error {
		id := tx.Bucket(bNames).Get(nameKey(name, domain))
		if id == nil {
			return ErrNotFound
		}
		return get(tx.Bucket(bIdentities), string(id), &out)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// AssignDomain gives every identity that has no domain the one named, and
// rebuilds the names bucket under addresses. It is the migration from a
// database in which every identity lived on the service's single domain:
// each stays exactly where it was, and from then on it stays there whatever
// domains come and go. It reports how many identities it moved,
// and does nothing once none is left to move.
//
// An identity whose name is already taken on that domain is left without
// one (skipped) and not failed on: the service has to start, and an operator
// can only move or delete the identity from a running Admin UI.
func (s *Store) AssignDomain(domain string) (moved, skipped int, err error) {
	domain = strings.ToLower(strings.TrimSpace(domain))
	if domain == "" {
		return 0, 0, errors.New("assign domain: no domain")
	}
	err = s.db.Update(func(tx *bolt.Tx) error {
		ids := tx.Bucket(bIdentities)
		var all []*Identity
		pending := 0
		if err := ids.ForEach(func(_, v []byte) error {
			var id Identity
			if err := json.Unmarshal(v, &id); err != nil {
				return err
			}
			if id.Domain == "" {
				pending++
			}
			all = append(all, &id)
			return nil
		}); err != nil {
			return err
		}
		if pending == 0 {
			return nil
		}
		// Identities that already have a domain keep their addresses first.
		sort.SliceStable(all, func(i, j int) bool { return all[i].Domain != "" && all[j].Domain == "" })
		owner := map[string]string{}
		for _, id := range all {
			if id.Domain == "" {
				if owner[string(nameKey(id.Name, domain))] != "" {
					skipped++
				} else {
					id.Domain = domain
					if err := put(ids, id.ID, id); err != nil {
						return err
					}
					moved++
				}
			}
			owner[string(nameKey(id.Name, id.Domain))] = id.ID
		}
		names := tx.Bucket(bNames)
		var old [][]byte
		_ = names.ForEach(func(k, _ []byte) error {
			old = append(old, append([]byte(nil), k...))
			return nil
		})
		for _, k := range old {
			if err := names.Delete(k); err != nil {
				return err
			}
		}
		for key, id := range owner {
			if err := names.Put([]byte(key), []byte(id)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	return moved, skipped, nil
}

// ListIdentities returns every identity sorted by domain, then name, so that
// a domain's identities are together.
func (s *Store) ListIdentities() ([]*Identity, error) {
	var out []*Identity
	err := s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bIdentities).ForEach(func(_, v []byte) error {
			var id Identity
			if err := json.Unmarshal(v, &id); err != nil {
				return err
			}
			out = append(out, &id)
			return nil
		})
	})
	sort.Slice(out, func(i, j int) bool {
		if out[i].Domain != out[j].Domain {
			return out[i].Domain < out[j].Domain
		}
		return out[i].Name < out[j].Name
	})
	return out, err
}

// DeleteIdentity removes an identity and its name; connections and invoices
// stay (revoked / historical) so the ledger keeps its referents.
func (s *Store) DeleteIdentity(id string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		var old Identity
		if err := get(tx.Bucket(bIdentities), id, &old); err != nil {
			return err
		}
		_ = tx.Bucket(bNames).Delete(nameKey(old.Name, old.Domain))
		now := time.Now().UTC()
		conns := tx.Bucket(bConnections)
		if err := conns.ForEach(func(k, v []byte) error {
			var c Connection
			if err := json.Unmarshal(v, &c); err != nil {
				return err
			}
			if c.IdentityID == id && c.RevokedAt == nil {
				c.RevokedAt = &now
				return put(conns, c.ID, &c)
			}
			return nil
		}); err != nil {
			return err
		}
		return tx.Bucket(bIdentities).Delete([]byte(id))
	})
}

// ---- connections ----

// PutConnection inserts or updates a connection and its pubkey index.
//
// A revocation is never undone. The caller's copy may be older than the
// record (a request loads its connection when it starts and may run for a
// minute), so a copy that does not know of a revocation does not erase it:
// the stored one is kept, and written into the caller's copy as well.
func (s *Store) PutConnection(c *Connection) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		var cur Connection
		if err := get(tx.Bucket(bConnections), c.ID, &cur); err == nil && cur.RevokedAt != nil && c.RevokedAt == nil {
			c.RevokedAt = cur.RevokedAt
		}
		if err := tx.Bucket(bConnByPK).Put([]byte(c.ClientPubkey), []byte(c.ID)); err != nil {
			return err
		}
		return put(tx.Bucket(bConnections), c.ID, c)
	})
}

// TouchConnection notes when a connection was last used and changes nothing
// else: the record is read and written in one transaction, so nothing a
// request has been holding since it started is written back.
func (s *Store) TouchConnection(id string, at time.Time) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		var c Connection
		if err := get(tx.Bucket(bConnections), id, &c); err != nil {
			return err
		}
		c.LastUsedAt = &at
		return put(tx.Bucket(bConnections), id, &c)
	})
}

// RevokeConnection marks a connection revoked, in one transaction, and
// returns it. One already revoked keeps the time it was first revoked at.
func (s *Store) RevokeConnection(id string, at time.Time) (*Connection, error) {
	var c Connection
	err := s.db.Update(func(tx *bolt.Tx) error {
		if err := get(tx.Bucket(bConnections), id, &c); err != nil {
			return err
		}
		if c.RevokedAt != nil {
			return nil
		}
		c.RevokedAt = &at
		return put(tx.Bucket(bConnections), id, &c)
	})
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// GetConnection fetches by id.
func (s *Store) GetConnection(id string) (*Connection, error) {
	var out Connection
	err := s.db.View(func(tx *bolt.Tx) error { return get(tx.Bucket(bConnections), id, &out) })
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// GetConnectionByClient fetches by client pubkey.
func (s *Store) GetConnectionByClient(pubkey string) (*Connection, error) {
	var out Connection
	err := s.db.View(func(tx *bolt.Tx) error {
		id := tx.Bucket(bConnByPK).Get([]byte(pubkey))
		if id == nil {
			return ErrNotFound
		}
		return get(tx.Bucket(bConnections), string(id), &out)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ListConnections returns connections, optionally filtered by identity,
// newest first.
func (s *Store) ListConnections(identityID string) ([]*Connection, error) {
	var out []*Connection
	err := s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bConnections).ForEach(func(_, v []byte) error {
			var c Connection
			if err := json.Unmarshal(v, &c); err != nil {
				return err
			}
			if identityID == "" || c.IdentityID == identityID {
				out = append(out, &c)
			}
			return nil
		})
	})
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, err
}

// ---- invoices ----

func invIndexKey(identityID string, created time.Time, hash string) []byte {
	var ts [8]byte
	binary.BigEndian.PutUint64(ts[:], ^uint64(created.UnixNano())) // newest first
	k := make([]byte, 0, len(identityID)+1+8+len(hash))
	k = append(k, identityID...)
	k = append(k, 0)
	k = append(k, ts[:]...)
	return append(k, hash...)
}

// AssignInvoiceAddresses records the address of every invoice that has none,
// from its identity, and is called at start, before any identity can be
// moved. An invoice issued before addresses were recorded was issued for the
// address its identity has at the first start afterwards, and only then: once
// the identity moves, nothing else says what that address was. An address
// that is recorded is never changed, so later starts do nothing to it.
// Deleted identities and identities without a domain leave their invoices
// unchanged.
//
// It reads every invoice, as OpenInvoices does on each reconcile.
func (s *Store) AssignInvoiceAddresses() error {
	return s.db.Update(func(tx *bolt.Tx) error {
		invoices := tx.Bucket(bInvoices)
		var updates []Invoice
		if err := invoices.ForEach(func(_, raw []byte) error {
			var inv Invoice
			if err := json.Unmarshal(raw, &inv); err != nil {
				return err
			}
			if inv.Address != "" {
				return nil
			}
			var id Identity
			if err := get(tx.Bucket(bIdentities), inv.IdentityID, &id); errors.Is(err, ErrNotFound) {
				return nil
			} else if err != nil {
				return err
			}
			if id.Domain != "" {
				inv.Address = id.Address()
				updates = append(updates, inv)
			}
			return nil
		}); err != nil {
			return err
		}
		for i := range updates {
			if err := put(invoices, updates[i].PaymentHash, &updates[i]); err != nil {
				return err
			}
		}
		return nil
	})
}

// UpdateInvoice applies fn to the stored invoice inside one write
// transaction, so a state change is decided against the row as it is, not as
// a caller read it a moment ago. fn returns false to leave the row alone.
// Used for every state transition: a settlement and a cancellation racing
// each other must not both win.
func (s *Store) UpdateInvoice(hash string, fn func(inv *Invoice) bool) (*Invoice, error) {
	var out Invoice
	err := s.db.Update(func(tx *bolt.Tx) error {
		if err := get(tx.Bucket(bInvoices), hash, &out); err != nil {
			return err
		}
		if !fn(&out) {
			return nil
		}
		return putInvoiceTx(tx, &out)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// PutInvoice inserts or updates an invoice and its indexes.
func (s *Store) PutInvoice(inv *Invoice) error {
	return s.db.Update(func(tx *bolt.Tx) error { return putInvoiceTx(tx, inv) })
}

func putInvoiceTx(tx *bolt.Tx, inv *Invoice) error {
	if err := tx.Bucket(bInvByIdent).Put(invIndexKey(inv.IdentityID, inv.CreatedAt, inv.PaymentHash), []byte{}); err != nil {
		return err
	}
	pz := tx.Bucket(bPendingZaps)
	if inv.ZapRequest != "" && inv.State == InvoiceOpen {
		if err := pz.Put([]byte(inv.PaymentHash), []byte{}); err != nil {
			return err
		}
	} else if inv.ZapRequest != "" && inv.State == InvoiceSettled && inv.ReceiptID == "" {
		// keep pending until the receipt is out
		if err := pz.Put([]byte(inv.PaymentHash), []byte{}); err != nil {
			return err
		}
	} else {
		_ = pz.Delete([]byte(inv.PaymentHash))
	}
	return put(tx.Bucket(bInvoices), inv.PaymentHash, inv)
}

// GetInvoice fetches by payment hash (hex).
func (s *Store) GetInvoice(hash string) (*Invoice, error) {
	var out Invoice
	err := s.db.View(func(tx *bolt.Tx) error { return get(tx.Bucket(bInvoices), hash, &out) })
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ListInvoices returns an identity's invoices newest first, up to limit,
// skipping offset.
func (s *Store) ListInvoices(identityID string, offset, limit int) ([]*Invoice, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var out []*Invoice
	err := s.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(bInvByIdent).Cursor()
		prefix := append([]byte(identityID), 0)
		inv := tx.Bucket(bInvoices)
		n := 0
		for k, _ := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, _ = c.Next() {
			if n < offset {
				n++
				continue
			}
			hash := string(k[len(prefix)+8:])
			var i Invoice
			if err := get(inv, hash, &i); err != nil {
				continue
			}
			out = append(out, &i)
			if len(out) >= limit {
				break
			}
		}
		return nil
	})
	return out, err
}

// InvoicesSettledShort lists an identity's settled invoices that were
// credited less than they asked for, in the order ListInvoices gives, of any
// age. Lightning does not settle an invoice for less than its amount, so
// there should be none: before 0.1.5:0 a payment between two identities of
// this node could settle one for the amount of another invoice with the same
// payment hash (design §17.6), and an operator who released anything on a
// settled invoice needs to be able to find those.
func (s *Store) InvoicesSettledShort(identityID string, limit int) ([]*Invoice, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var out []*Invoice
	err := s.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(bInvByIdent).Cursor()
		prefix := append([]byte(identityID), 0)
		inv := tx.Bucket(bInvoices)
		for k, _ := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, _ = c.Next() {
			var i Invoice
			if err := get(inv, string(k[len(prefix)+8:]), &i); err != nil || !i.SettledShort() {
				continue
			}
			out = append(out, &i)
			if len(out) >= limit {
				break
			}
		}
		return nil
	})
	return out, err
}

// PendingZaps lists payment hashes whose zap flow is not finished.
func (s *Store) PendingZaps() ([]string, error) {
	var out []string
	err := s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bPendingZaps).ForEach(func(k, _ []byte) error {
			out = append(out, string(k))
			return nil
		})
	})
	return out, err
}

// OpenInvoices lists invoices still open (for expiry sweeps).
func (s *Store) OpenInvoices() ([]*Invoice, error) {
	var out []*Invoice
	err := s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bInvoices).ForEach(func(_, v []byte) error {
			var i Invoice
			if err := json.Unmarshal(v, &i); err != nil {
				return err
			}
			if i.State == InvoiceOpen {
				out = append(out, &i)
			}
			return nil
		})
	})
	return out, err
}

// ---- NWC requests ----

// ClaimRequest records that an NWC request is being handled and reports
// whether this is the first time it has been seen. The record is written
// before the request runs and outlives the process, so a request a relay
// delivers again — in a minute or after a restart — is not run again. A
// request that was claimed and then interrupted is not retried either: for a
// payment, running at most once is the safe side to fail on.
//
// The record is dropped once now is past until, which the caller sets to the
// moment the request would be refused for its age anyway.
func (s *Store) ClaimRequest(eventID string, until, now time.Time) (bool, error) {
	if eventID == "" {
		return false, errors.New("claim: empty request id")
	}
	first := false
	err := s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bNWCRequests)
		var stale [][]byte
		_ = b.ForEach(func(k, v []byte) error {
			if len(v) != 8 || int64(binary.BigEndian.Uint64(v)) < now.Unix() {
				stale = append(stale, append([]byte(nil), k...))
			}
			return nil
		})
		for _, k := range stale {
			if err := b.Delete(k); err != nil {
				return err
			}
		}
		if b.Get([]byte(eventID)) != nil {
			return nil
		}
		first = true
		var v [8]byte
		binary.BigEndian.PutUint64(v[:], uint64(until.Unix()))
		return b.Put([]byte(eventID), v[:])
	})
	return first && err == nil, err
}

// ---- meta ----

// GetMeta reads the bookkeeping record.
func (s *Store) GetMeta() (Meta, error) {
	var m Meta
	err := s.db.View(func(tx *bolt.Tx) error {
		err := get(tx.Bucket(bMeta), "meta", &m)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return err
	})
	return m, err
}

// PutMeta writes the bookkeeping record.
func (s *Store) PutMeta(m Meta) error {
	return s.db.Update(func(tx *bolt.Tx) error { return put(tx.Bucket(bMeta), "meta", m) })
}

// GetSettings reads the operator settings; ok is false when none were ever
// saved, so the caller applies its defaults.
func (s *Store) GetSettings() (Settings, bool, error) {
	var st Settings
	err := s.db.View(func(tx *bolt.Tx) error { return get(tx.Bucket(bMeta), "settings", &st) })
	if errors.Is(err, ErrNotFound) {
		return st, false, nil
	}
	return st, err == nil, err
}

// PutSettings writes the operator settings.
func (s *Store) PutSettings(st Settings) error {
	st.UpdatedAt = time.Now().UTC()
	return s.db.Update(func(tx *bolt.Tx) error { return put(tx.Bucket(bMeta), "settings", st) })
}

// Reseal re-encrypts every sealed field from old to new (master key rotation).
func (s *Store) Reseal(old, fresh *Sealer) error {
	reseal := func(v []byte) ([]byte, error) {
		if len(v) == 0 {
			return v, nil
		}
		pt, err := old.Open(v)
		if err != nil {
			return nil, err
		}
		return fresh.Seal(pt)
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		ids := tx.Bucket(bIdentities)
		if err := ids.ForEach(func(k, v []byte) error {
			var id Identity
			if err := json.Unmarshal(v, &id); err != nil {
				return err
			}
			var err error
			if id.ZapSecretEnc, err = reseal(id.ZapSecretEnc); err != nil {
				return fmt.Errorf("identity %s zap key: %w", id.Address(), err)
			}
			if id.NWCSecretEnc, err = reseal(id.NWCSecretEnc); err != nil {
				return fmt.Errorf("identity %s nwc key: %w", id.Address(), err)
			}
			return put(ids, id.ID, &id)
		}); err != nil {
			return err
		}
		pays := tx.Bucket(bPayments)
		if err := pays.ForEach(func(k, v []byte) error {
			var p Payment
			if err := json.Unmarshal(v, &p); err != nil {
				return err
			}
			if len(p.PreimageEnc) == 0 {
				return nil
			}
			var err error
			if p.PreimageEnc, err = reseal(p.PreimageEnc); err != nil {
				return err
			}
			return put(pays, p.PaymentHash, &p)
		}); err != nil {
			return err
		}
		invs := tx.Bucket(bInvoices)
		return invs.ForEach(func(k, v []byte) error {
			var inv Invoice
			if err := json.Unmarshal(v, &inv); err != nil {
				return err
			}
			if len(inv.PreimageEnc) == 0 {
				return nil
			}
			var err error
			if inv.PreimageEnc, err = reseal(inv.PreimageEnc); err != nil {
				return err
			}
			return put(invs, inv.PaymentHash, &inv)
		})
	})
}

// ---- payments ----

var (
	bPayments    = []byte("payments")     // payment hash -> Payment
	bPayByIdent  = []byte("pay_by_ident") // identity id + 0x00 + inv(created) + hash -> ""
	bPayByConn   = []byte("pay_by_conn")  // connection id + 0x00 + inv(created) + hash -> ""
	bAdjustments = []byte("adjustments")  // id -> Adjustment
	bAdjByIdent  = []byte("adj_by_ident") // identity id + 0x00 + inv(created) + id -> ""
)

func (s *Store) ensurePaymentBuckets() error {
	return s.db.Update(func(tx *bolt.Tx) error {
		for _, b := range [][]byte{bPayments, bPayByIdent, bPayByConn, bAdjustments, bAdjByIdent} {
			if _, err := tx.CreateBucketIfNotExists(b); err != nil {
				return err
			}
		}
		return nil
	})
}

// PutPayment inserts or updates a payment and its indexes. There is one row
// per payment hash — a retry of a failed payment replaces it — so the old
// row's index entries are removed first: two entries for one row would count
// the payment twice in every balance and budget.
func (s *Store) PutPayment(p *Payment) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		var old Payment
		if err := get(tx.Bucket(bPayments), p.PaymentHash, &old); err == nil {
			if !old.CreatedAt.Equal(p.CreatedAt) || old.IdentityID != p.IdentityID {
				_ = tx.Bucket(bPayByIdent).Delete(invIndexKey(old.IdentityID, old.CreatedAt, old.PaymentHash))
			}
			if !old.CreatedAt.Equal(p.CreatedAt) || old.ConnectionID != p.ConnectionID {
				_ = tx.Bucket(bPayByConn).Delete(invIndexKey(old.ConnectionID, old.CreatedAt, old.PaymentHash))
			}
		}
		if err := tx.Bucket(bPayByIdent).Put(invIndexKey(p.IdentityID, p.CreatedAt, p.PaymentHash), []byte{}); err != nil {
			return err
		}
		if err := tx.Bucket(bPayByConn).Put(invIndexKey(p.ConnectionID, p.CreatedAt, p.PaymentHash), []byte{}); err != nil {
			return err
		}
		return put(tx.Bucket(bPayments), p.PaymentHash, p)
	})
}

// GetPayment fetches by payment hash.
func (s *Store) GetPayment(hash string) (*Payment, error) {
	var out Payment
	err := s.db.View(func(tx *bolt.Tx) error { return get(tx.Bucket(bPayments), hash, &out) })
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ListPayments returns an identity's payments newest first.
func (s *Store) ListPayments(identityID string, offset, limit int) ([]*Payment, error) {
	return s.listPaymentsBy(bPayByIdent, identityID, offset, limit)
}

// ListConnectionPayments returns a connection's payments newest first.
func (s *Store) ListConnectionPayments(connectionID string, offset, limit int) ([]*Payment, error) {
	return s.listPaymentsBy(bPayByConn, connectionID, offset, limit)
}

func (s *Store) listPaymentsBy(index []byte, id string, offset, limit int) ([]*Payment, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var out []*Payment
	err := s.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(index).Cursor()
		prefix := append([]byte(id), 0)
		pays := tx.Bucket(bPayments)
		n := 0
		for k, _ := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, _ = c.Next() {
			if n < offset {
				n++
				continue
			}
			var p Payment
			if err := get(pays, string(k[len(prefix)+8:]), &p); err != nil {
				continue
			}
			out = append(out, &p)
			if len(out) >= limit {
				break
			}
		}
		return nil
	})
	return out, err
}

// ConnectionSpent sums a connection's settled and pending payments (amount
// plus fee, or fee limit while pending) since `since` (zero = all time).
func (s *Store) ConnectionSpent(connectionID string, since time.Time) (int64, error) {
	var sum amount.Total
	err := s.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(bPayByConn).Cursor()
		prefix := append([]byte(connectionID), 0)
		pays := tx.Bucket(bPayments)
		for k, _ := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, _ = c.Next() {
			var p Payment
			if err := get(pays, string(k[len(prefix)+8:]), &p); err != nil {
				continue
			}
			if !since.IsZero() && p.CreatedAt.Before(since) {
				break // newest first: everything after is older
			}
			switch p.State {
			case PaymentSettled:
				sum.Add(p.AmountMsat)
				sum.Add(p.FeeMsat)
			case PaymentPending:
				sum.Add(p.AmountMsat)
				sum.Add(p.FeeLimitMsat)
			}
		}
		return nil
	})
	return sum.Int64(), err
}

// PendingPayments lists payments still pending (for reconciliation).
func (s *Store) PendingPayments() ([]*Payment, error) {
	var out []*Payment
	err := s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bPayments).ForEach(func(_, v []byte) error {
			var p Payment
			if err := json.Unmarshal(v, &p); err != nil {
				return err
			}
			if p.State == PaymentPending {
				out = append(out, &p)
			}
			return nil
		})
	})
	return out, err
}

// ---- adjustments and balance ----

// PutAdjustment records an operator credit or debit.
func (s *Store) PutAdjustment(a *Adjustment) error {
	if a.AmountMsat == 0 {
		return errors.New("adjustment amount must not be zero")
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		if err := tx.Bucket(bAdjByIdent).Put(invIndexKey(a.IdentityID, a.CreatedAt, a.ID), []byte{}); err != nil {
			return err
		}
		return put(tx.Bucket(bAdjustments), a.ID, a)
	})
}

// ListAdjustments returns an identity's adjustments newest first.
func (s *Store) ListAdjustments(identityID string, offset, limit int) ([]*Adjustment, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var out []*Adjustment
	err := s.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(bAdjByIdent).Cursor()
		prefix := append([]byte(identityID), 0)
		adj := tx.Bucket(bAdjustments)
		n := 0
		for k, _ := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, _ = c.Next() {
			if n < offset {
				n++
				continue
			}
			var a Adjustment
			if err := get(adj, string(k[len(prefix)+8:]), &a); err != nil {
				continue
			}
			out = append(out, &a)
			if len(out) >= limit {
				break
			}
		}
		return nil
	})
	return out, err
}

// IdentityBalance folds an identity's whole ledger — settled invoices,
// settled and pending payments, operator adjustments — into one position,
// inside a single read transaction so the parts agree.
func (s *Store) IdentityBalance(identityID string) (Balance, error) {
	var b Balance
	// Each figure is summed whole and brought to int64 once (amount.Total).
	// Stopping at the ends of int64 on the way can misstate a balance that
	// fits: a large credit and a large debit, as adjustments stored by an
	// early version can be, cancel in the true sum and not in a stepped one.
	var received, sent, inFlight, adjusted amount.Total
	prefix := append([]byte(identityID), 0)
	err := s.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(bInvByIdent).Cursor()
		inv := tx.Bucket(bInvoices)
		for k, _ := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, _ = c.Next() {
			var i Invoice
			if err := get(inv, string(k[len(prefix)+8:]), &i); err != nil || i.State != InvoiceSettled {
				continue
			}
			if i.AmtPaidMsat > 0 {
				received.Add(i.AmtPaidMsat)
			} else {
				received.Add(i.AmountMsat)
			}
		}
		c = tx.Bucket(bPayByIdent).Cursor()
		pays := tx.Bucket(bPayments)
		for k, _ := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, _ = c.Next() {
			var p Payment
			if err := get(pays, string(k[len(prefix)+8:]), &p); err != nil {
				continue
			}
			switch p.State {
			case PaymentSettled:
				sent.Add(p.AmountMsat)
				sent.Add(p.FeeMsat)
			case PaymentPending:
				inFlight.Add(p.AmountMsat)
				inFlight.Add(p.FeeLimitMsat)
			}
		}
		c = tx.Bucket(bAdjByIdent).Cursor()
		adj := tx.Bucket(bAdjustments)
		for k, _ := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, _ = c.Next() {
			var a Adjustment
			if err := get(adj, string(k[len(prefix)+8:]), &a); err != nil {
				continue
			}
			adjusted.Add(a.AmountMsat)
		}
		return nil
	})
	// What is available is worked out from the whole figures, and only what
	// is returned is brought to int64. None of it wraps: a row with an
	// amount no payment can have counts as far too much, never as less than
	// nothing.
	available := received
	available.Plus(adjusted)
	available.Minus(sent)
	available.Minus(inFlight)
	b.Received, b.Sent, b.InFlight, b.Adjusted, b.Available = received.Int64(), sent.Int64(), inFlight.Int64(), adjusted.Int64(), available.Int64()
	return b, err
}
