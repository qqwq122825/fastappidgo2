package verifier

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"math/big"
)

const nHex = "AC6BDB41324A9A9BF166DE5E1389582FAF72B6651987EE07FC3192943DB56050A37329CBB4A099ED8193E0757767A13DD52312AB4B03310DCD7F48A9DA04FD50E8083969EDB767B0CF6095179A163AB3661A05FBD5FAAAE82918A9962F0B93B855F97993EC975EEAA80D740ADBF4FF747359D041D5C33EA71D281E446B14773BCA97B43A23FB801676BD207A436C6481F1D2B9078717461A5B9D32E688F87748544523B524B0D57D5EA77A2775D2ECFA032CFBDBF52FB3786160279004E57AE6AF874E7303CE53299CCC041C7BC308D82A5698F3A8D0C38271AE35F8E9DBFBB694B5C803D89F7AE435DE236D525F54759B65E372FCD68EF20FA7111F9E4AFF73"

var (
	srpN, _    = new(big.Int).SetString(nHex, 16)
	srpG       = big.NewInt(2)
	nBytes     = (srpN.BitLen() + 7) / 8
	hN         = hashBytes(srpN.Bytes())
	hG         = hashBytes(leftPad(srpG.Bytes(), nBytes))
	hNXorG     = xorBytes(hN, hG)
	multiplier = new(big.Int).SetBytes(hashBytes(srpN.Bytes(), leftPad(srpG.Bytes(), nBytes)))
)

type srpClient struct {
	username    []byte
	password    string
	a, A        *big.Int
	ABytes      []byte
	key, m1, m2 []byte
}

func newSRP(username, password string) (*srpClient, error) {
	private := make([]byte, 32)
	if _, err := rand.Read(private); err != nil {
		return nil, err
	}
	return newSRPPrivate(username, password, private)
}

func newSRPPrivate(username, password string, private []byte) (*srpClient, error) {
	if len(username) > 4096 || len(password) > 4096 || len(private) == 0 {
		return nil, errors.New("invalid SRP input")
	}
	a := new(big.Int).SetBytes(private)
	if a.Sign() == 0 {
		return nil, errors.New("invalid SRP private value")
	}
	A := new(big.Int).Exp(srpG, a, srpN)
	return &srpClient{username: []byte(username), password: password, a: a, A: A, ABytes: A.Bytes()}, nil
}

func (c *srpClient) processChallenge(salt, bRaw []byte, iterations int, protocol string) ([]byte, error) {
	if len(salt) < 1 || len(salt) > 1024 || len(bRaw) < 1 || len(bRaw) > nBytes+1 || iterations < 1 || iterations > 1_000_000 {
		return nil, errors.New("invalid SRP challenge")
	}
	if protocol != "s2k" && protocol != "s2k_fo" {
		return nil, errors.New("unsupported password protocol")
	}
	B := new(big.Int).SetBytes(bRaw)
	if new(big.Int).Mod(new(big.Int).Set(B), srpN).Sign() == 0 {
		return nil, errors.New("invalid server public key")
	}
	bMinimal := B.Bytes()
	u := new(big.Int).SetBytes(hashBytes(c.ABytes, bMinimal))
	if u.Sign() == 0 {
		return nil, errors.New("invalid scrambling parameter")
	}
	passwordHash := sha256.Sum256([]byte(c.password))
	secret := passwordHash[:]
	if protocol == "s2k_fo" {
		encoded := make([]byte, hex.EncodedLen(len(secret)))
		hex.Encode(encoded, secret)
		secret = encoded
	}
	derived := pbkdf2SHA256(secret, salt, iterations, 32)
	inner := hashBytes([]byte(":"), derived)
	x := new(big.Int).SetBytes(hashBytes(salt, inner))
	gx := new(big.Int).Exp(srpG, x, srpN)
	kgx := new(big.Int).Mul(multiplier, gx)
	base := new(big.Int).Sub(B, kgx)
	base.Mod(base, srpN)
	if base.Sign() < 0 {
		base.Add(base, srpN)
	}
	exponent := new(big.Int).Mul(u, x)
	exponent.Add(exponent, c.a)
	shared := new(big.Int).Exp(base, exponent, srpN)
	c.key = hashBytes(shared.Bytes())
	c.m1 = hashBytes(hNXorG, hashBytes(c.username), salt, c.ABytes, bMinimal, c.key)
	c.m2 = hashBytes(c.ABytes, c.m1, c.key)
	return append([]byte(nil), c.m1...), nil
}

func (c *srpClient) verifyM2(value []byte) bool {
	return len(value) == 32 && len(c.m2) == 32 && subtle.ConstantTimeCompare(value, c.m2) == 1
}

func hashBytes(parts ...[]byte) []byte {
	h := sha256.New()
	for _, part := range parts {
		_, _ = h.Write(part)
	}
	return h.Sum(nil)
}
func leftPad(value []byte, size int) []byte {
	if len(value) >= size {
		return append([]byte(nil), value...)
	}
	out := make([]byte, size)
	copy(out[size-len(value):], value)
	return out
}
func xorBytes(a, b []byte) []byte {
	n := min(len(a), len(b))
	out := make([]byte, n)
	for i := 0; i < n; i++ {
		out[i] = a[i] ^ b[i]
	}
	return out
}

func pbkdf2SHA256(password, salt []byte, iterations, keyLen int) []byte {
	if iterations < 1 || keyLen < 1 {
		return nil
	}
	out := make([]byte, 0, keyLen)
	for block := uint32(1); len(out) < keyLen; block++ {
		counter := []byte{byte(block >> 24), byte(block >> 16), byte(block >> 8), byte(block)}
		mac := hmac.New(sha256.New, password)
		_, _ = mac.Write(salt)
		_, _ = mac.Write(counter)
		u := mac.Sum(nil)
		t := append([]byte(nil), u...)
		for i := 1; i < iterations; i++ {
			mac = hmac.New(sha256.New, password)
			_, _ = mac.Write(u)
			u = mac.Sum(nil)
			for j := range t {
				t[j] ^= u[j]
			}
		}
		out = append(out, t...)
	}
	return out[:keyLen]
}
