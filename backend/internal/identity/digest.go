package identity

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"hash"

	"github.com/aws300/agentbox/backend/internal/core"
)

// Field markers of the digest encoding. Every field is written as its marker,
// the length of its value as 8 bytes big endian, and the value. A list is
// preceded by a count field. Because each value carries its type and its
// length, two different tuples never produce the same byte sequence, whatever
// characters the values contain.
const (
	fieldDomain    = 'D'
	fieldIssuer    = 'I'
	fieldCount     = 'N'
	fieldPartition = 'P'
	fieldKind      = 'K'
	fieldSubject   = 'S'
	fieldActor     = 'A'
	fieldNoActor   = 'Z'
	fieldJTI       = 'J'
	fieldToken     = 'T'
	fieldQuota     = 'Q'
)

// Digest domains. A digest of one domain never equals one of another.
const (
	domainOwner   = "agentbox/owner/v1"
	domainUser    = "agentbox/user/v1"
	domainQuota   = "agentbox/quota/v1"
	domainToken   = "agentbox/token/v1"
	domainSubject = "agentbox/subject/v1"
)

// Prefixes of the revocation keys in core.Store.
const (
	revokedTokenPrefix   = "identity:token:"
	revokedSubjectPrefix = "identity:subject:"
)

type tuple struct{ h hash.Hash }

func newTuple(domain string) *tuple {
	t := &tuple{h: sha256.New()}
	t.field(fieldDomain, domain)

	return t
}

func (t *tuple) field(marker byte, value string) {
	var head [9]byte

	head[0] = marker
	binary.BigEndian.PutUint64(head[1:], uint64(len(value)))
	t.h.Write(head[:])
	t.h.Write([]byte(value))
}

func (t *tuple) count(n int) {
	var head [9]byte

	head[0] = fieldCount
	binary.BigEndian.PutUint64(head[1:], uint64(n)) //nolint:gosec // a slice length is never negative
	t.h.Write(head[:])
}

func (t *tuple) list(marker byte, values []string) {
	t.count(len(values))

	for _, v := range values {
		t.field(marker, v)
	}
}

func (t *tuple) sum() string {
	return hex.EncodeToString(t.h.Sum(nil))
}

// OwnerKey is the key every resource of a principal is stored under: a digest
// of (issuer, partition values, kind, subject, actor). An absent actor has
// its own marker, so it differs from an empty one and from any present one.
func OwnerKey(issuer string, partition []string, kind core.Kind, subject, actor string) string {
	t := newTuple(domainOwner)
	t.field(fieldIssuer, issuer)
	t.list(fieldPartition, partition)
	t.field(fieldKind, string(kind))
	t.field(fieldSubject, subject)

	if actor == "" {
		t.field(fieldNoActor, "")
	} else {
		t.field(fieldActor, actor)
	}

	return t.sum()
}

// UserKey is the digest of (issuer, partition values, subject). It is the
// same for a user and for an agent acting for that user. A workload has none:
// the caller sets it to "" for core.KindWorkload.
func UserKey(issuer string, partition []string, subject string) string {
	t := newTuple(domainUser)
	t.field(fieldIssuer, issuer)
	t.list(fieldPartition, partition)
	t.field(fieldSubject, subject)

	return t.sum()
}

// quotaKey is the digest of (issuer, partition values, quota values).
func quotaKey(issuer string, partition, values []string) string {
	t := newTuple(domainQuota)
	t.field(fieldIssuer, issuer)
	t.list(fieldPartition, partition)
	t.list(fieldQuota, values)

	return t.sum()
}

// TokenID is the identifier of a token in audit records and on the
// revocation list: the digest of the issuer and the token's jti. It cannot be
// turned back into either.
func TokenID(issuer, jti string) string {
	t := newTuple(domainToken)
	t.field(fieldIssuer, issuer)
	t.field(fieldJTI, jti)

	return t.sum()
}

// tokenIDFromToken identifies a token of an issuer that omits jti by the
// digest of the issuer and the verified token itself.
func tokenIDFromToken(issuer, rawToken string) string {
	t := newTuple(domainToken)
	t.field(fieldIssuer, issuer)
	t.field(fieldToken, rawToken)

	return t.sum()
}

// TokenHash is the SHA-256 of an access token, base64url without padding:
// the "ath" value of RFC 9449 §4.2. Something issued for one token (a
// workspace grant) names the token by it.
func TokenHash(rawToken string) string {
	sum := sha256.Sum256([]byte(rawToken))

	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// TokenRevocationKey is the core.Store revocation key of one token. tokenID
// is Principal.TokenID, or TokenID(issuer, jti) when only the jti is known.
// Revoke it for at least the remaining lifetime of the token:
//
//	store.Revoke(ctx, identity.TokenRevocationKey(identity.TokenID(iss, jti)), ttl)
func TokenRevocationKey(tokenID string) string {
	return revokedTokenPrefix + tokenID
}

// SubjectRevocationKey is the core.Store revocation key of a subject: while
// it is revoked, every token of the issuer with these partition values and
// this subject is rejected, whatever its kind or actor. partition holds the
// values of the issuer's partition claims, in mapping order. The key is a
// digest; the subject does not appear in the store.
func SubjectRevocationKey(issuer string, partition []string, subject string) string {
	t := newTuple(domainSubject)
	t.field(fieldIssuer, issuer)
	t.list(fieldPartition, partition)
	t.field(fieldSubject, subject)

	return revokedSubjectPrefix + t.sum()
}
