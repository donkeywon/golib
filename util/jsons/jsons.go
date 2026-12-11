package jsons

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/goccy/go-json/jsontext"
	"github.com/goccy/go-json/v2"
)

var GeneralOptions = json.JoinOptions(
	json.WithMarshalers(json.MarshalToFunc[time.Duration](
		func(enc *jsontext.Encoder, d time.Duration) error {
			return enc.WriteToken(jsontext.String(d.String()))
		},
	)),
	json.WithUnmarshalers(json.UnmarshalFromFunc(
		func(dec *jsontext.Decoder, d *time.Duration) error {
			tok, err := dec.ReadToken()
			if err != nil {
				return err
			}
			switch tok.Kind() {
			case 'n':
				*d = 0
				return nil
			case '"':
				parsed, err := time.ParseDuration(tok.String())
				if err != nil {
					return err
				}
				*d = parsed
				return nil
			default:
				return fmt.Errorf("duration must be a JSON string or null, got %v", tok.Kind())
			}
		},
	)),
)

func MustMarshalToString(v any) string {
	b, err := json.Marshal(v, GeneralOptions)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func MustUnmarshalFromString(s string, v any) {
	err := json.UnmarshalRead(strings.NewReader(s), v, GeneralOptions)
	if err != nil {
		panic(err)
	}
}

func Marshal(in any, opts ...json.Options) ([]byte, error) {
	if len(opts) == 0 {
		return json.Marshal(in, GeneralOptions)
	}
	return json.Marshal(in, GeneralOptions, json.JoinOptions(opts...))
}

func Unmarshal(in []byte, out any, opts ...json.Options) error {
	if len(opts) == 0 {
		return json.Unmarshal(in, out, GeneralOptions)
	}
	return json.Unmarshal(in, out, GeneralOptions, json.JoinOptions(opts...))
}

func MarshalWrite(out io.Writer, in any, opts ...json.Options) error {
	if len(opts) == 0 {
		return json.MarshalWrite(out, in, GeneralOptions)
	}
	return json.MarshalWrite(out, in, GeneralOptions, json.JoinOptions(opts...))
}

func UnmarshalRead(in io.Reader, out any, opts ...json.Options) error {
	if len(opts) == 0 {
		return json.UnmarshalRead(in, out, GeneralOptions)
	}
	return json.UnmarshalRead(in, out, GeneralOptions, json.JoinOptions(opts...))
}

func MarshalEncode(out *jsontext.Encoder, in any, opts ...json.Options) error {
	if len(opts) == 0 {
		return json.MarshalEncode(out, in, GeneralOptions)
	}
	return json.MarshalEncode(out, in, GeneralOptions, json.JoinOptions(opts...))
}

func UnmarshalDecode(in *jsontext.Decoder, out any, opts ...json.Options) error {
	if len(opts) == 0 {
		return json.UnmarshalDecode(in, out, GeneralOptions)
	}
	return json.UnmarshalDecode(in, out, GeneralOptions, json.JoinOptions(opts...))
}
