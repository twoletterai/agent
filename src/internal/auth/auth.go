// Package auth checks the token clients log in with.
package auth

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
)

// Token is the token clients must send. The zero Token accepts nobody.
type Token struct {
	hash [sha256.Size]byte
	set  bool
}

// NewToken returns a Token, which must not be empty.
func NewToken(token string) (Token, error) {
	if token == "" {
		return Token{}, errors.New("the client token is empty")
	}
	return Token{hash: sha256.Sum256([]byte(token)), set: true}, nil
}

// Matches reports whether token is the right one. Hashing makes the
// comparison take the same time whatever the token, its length included.
func (t Token) Matches(token string) bool {
	hash := sha256.Sum256([]byte(token))
	return t.set && subtle.ConstantTimeCompare(hash[:], t.hash[:]) == 1
}
