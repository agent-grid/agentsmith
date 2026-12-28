package pause

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	doStatus  = "status"
	doPause   = "pause"
	doSeal    = "seal"
	doThaw    = "thaw"
	doRelease = "release"

	// How the power-off ended that a sealed pause was for.
	outcomeFailed    = "failed"
	outcomeOff       = "off"
	outcomeNeverSent = "never_sent"

	// signPrefix is signed in front of the payload, so that no signature made
	// for something else is good here.
	signPrefix = "agentsmith-pause/v1\n"

	maxValid = 2 * time.Minute
)

// envelope is what comes in. Only {"v":1,"do":"status"} needs no signature.
type envelope struct {
	V       int    `json:"v"`
	Do      string `json:"do,omitempty"`
	Key     string `json:"key,omitempty"`     // the signer's name in the owner's file
	Payload string `json:"payload,omitempty"` // base64 of the signed bytes, which are a request
	Sig     string `json:"sig,omitempty"`     // base64 of the signature
}

// request is the signed part.
type request struct {
	Do      string `json:"do"`
	Host    string `json:"host"`
	Boot    string `json:"boot"`    // this boot, as an answer names it
	ID      string `json:"id"`      // of the pause
	Expires int64  `json:"expires"` // Unix seconds

	// From the scaler.
	Generation int64  `json:"generation,omitempty"`
	Seq        int64  `json:"seq,omitempty"`
	AzureID    string `json:"azure_request_id,omitempty"` // of the power-off, unless it was never sent

	// From an operator.
	Operator string `json:"operator,omitempty"`
	Reason   string `json:"reason,omitempty"`

	Outcome string `json:"outcome,omitempty"`
}

var (
	idRE      = regexp.MustCompile(`^[0-9a-f]{32}$`)
	bootRE    = regexp.MustCompile(`^[0-9a-f]{12}$`)
	azureIDRE = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
)

func readEnvelope(data []byte) (envelope, error) {
	var env envelope
	if len(data) > maxInput {
		return env, errors.New("too long")
	}
	if err := strict(data, &env); err != nil {
		return env, err
	}
	signed := env.Key != "" && env.Payload != "" && env.Sig != ""
	if env.V != 1 || signed == (env.Do != "") || env.Do != "" && env != (envelope{V: 1, Do: doStatus}) {
		return env, errors.New("neither a status nor a signed request")
	}
	return env, nil
}

// verify returns the signed bytes and who signed them. Nothing in the payload
// is read before its signature is found good.
func (o owner) verify(env envelope) (payload []byte, by signer, err error) {
	payload, err1 := base64.StdEncoding.Strict().DecodeString(env.Payload)
	sig, err2 := base64.StdEncoding.Strict().DecodeString(env.Sig)
	if err1 != nil || err2 != nil {
		return nil, signer{}, refuse(codeRequest)
	}
	for _, s := range append([]signer{o.Scaler}, o.Operators...) {
		if s.Name == env.Key && ed25519.Verify(s.Key, append([]byte(signPrefix), payload...), sig) {
			return payload, s, nil
		}
	}
	return nil, signer{}, refuse(codeSignature)
}

// readRequest reads a payload that by has signed. The scaler may ask for
// everything but a release, an operator for a release only.
func readRequest(payload []byte, by signer, operator bool) (request, error) {
	var r request
	if err := strict(payload, &r); err != nil {
		return r, refuse(codeRequest)
	}
	settled := r.Outcome == outcomeFailed || r.Outcome == outcomeOff || r.Outcome == outcomeNeverSent
	ok := nameRE.MatchString(r.Host) && bootRE.MatchString(r.Boot) && idRE.MatchString(r.ID)
	switch {
	case operator:
		ok = ok && r.Do == doRelease && r.Operator == by.Name && settled && printable(r.Reason) &&
			r.Generation == 0 && r.Seq == 0 && r.AzureID == ""
	case r.Generation < 1 || r.Seq < 1 || r.Operator != "" || r.Reason != "":
		ok = false
	case r.Do == doThaw && r.Outcome != "":
		sent := r.Outcome != outcomeNeverSent
		ok = ok && settled && sent == azureIDRE.MatchString(r.AzureID) && sent == (r.AzureID != "")
	default:
		ok = ok && (r.Do == doPause || r.Do == doSeal || r.Do == doThaw) && r.Outcome == "" && r.AzureID == ""
	}
	if !ok {
		return r, refuse(codeRequest)
	}
	return r, nil
}

func printable(s string) bool {
	return s != "" && len(s) <= 200 && utf8.ValidString(s) &&
		strings.IndexFunc(s, func(r rune) bool { return !unicode.IsPrint(r) }) < 0
}

// strict decodes one JSON value. Unlike encoding/json alone it takes no
// unknown field, no field twice, none in another case, and nothing after it.
func strict(data []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	if err := distinct(d); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("something follows the JSON")
	}
	d = json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	return d.Decode(v)
}

func distinct(d *json.Decoder) error {
	t, err := d.Token()
	if err != nil {
		return err
	}
	open, ok := t.(json.Delim)
	if !ok {
		return nil
	}
	seen := map[string]bool{}
	for d.More() {
		if open == '{' {
			t, err := d.Token()
			if err != nil {
				return err
			}
			name, _ := t.(string)
			if seen[name] || name != strings.ToLower(name) {
				return errors.New("a field is named twice or in capitals")
			}
			seen[name] = true
		}
		if err := distinct(d); err != nil {
			return err
		}
	}
	_, err = d.Token()
	return err
}
