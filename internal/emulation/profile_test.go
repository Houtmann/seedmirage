package emulation

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func baseJSON(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile("profiles/qbittorrent-5.3.1.json")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestParseRejects(t *testing.T) {
	base := baseJSON(t)
	// mutate decodes the base JSON into a map, applies f, re-encodes.
	mutate := func(f func(m map[string]any)) []byte {
		var m map[string]any
		if err := json.Unmarshal(base, &m); err != nil {
			t.Fatal(err)
		}
		f(m)
		out, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	query := func(m map[string]any) []any { return m["query"].([]any) }

	cases := []struct {
		name string
		data []byte
		want string
	}{
		{"unknown field", mutate(func(m map[string]any) { m["surprise"] = 1 }), "unknown field"},
		{"data after the object", append(append([]byte{}, base...), []byte(" {}")...), "after"},
		{"schema", mutate(func(m map[string]any) { m["schema"] = 2 }), "schema"},
		{"name", mutate(func(m map[string]any) { m["name"] = "other-1" }), "name"},
		{"released", mutate(func(m map[string]any) { m["released"] = "yesterday" }), "released"},
		{"source", mutate(func(m map[string]any) { m["source"] = "imported" }), "source"},
		{"empty references", mutate(func(m map[string]any) { m["references"] = []any{} }), "references"},
		{"peer_id too short", mutate(func(m map[string]any) {
			m["peerId"].(map[string]any)["suffix"] = "[a-z]{11}"
		}), "bytes"},
		{"peer_id variable length", mutate(func(m map[string]any) {
			m["peerId"].(map[string]any)["suffix"] = "[a-z]{11,12}"
		}), "bytes"},
		{"uncompilable suffix", mutate(func(m map[string]any) {
			m["peerId"].(map[string]any)["suffix"] = "(["
		}), "suffix"},
		{"prefix and prefixHex", mutate(func(m map[string]any) {
			m["peerId"].(map[string]any)["prefixHex"] = "2d"
		}), "exclusive"},
		{"unknown scope", mutate(func(m map[string]any) {
			m["peerId"].(map[string]any)["renewal"] = map[string]any{"scope": "always"}
		}), "scope"},
		{"unknown checksum", mutate(func(m map[string]any) {
			m["peerId"].(map[string]any)["checksum"] = "crc"
		}), "checksum"},
		{"invalid key pattern", mutate(func(m map[string]any) {
			m["key"].(map[string]any)["pattern"] = "(["
		}), "key.pattern"},
		{"hex", mutate(func(m map[string]any) { m["encoding"].(map[string]any)["hex"] = "mixed" }), "encoding.hex"},
		{"alphanumeric keep", mutate(func(m map[string]any) { m["encoding"].(map[string]any)["keep"] = "a" }), "encoding.keep"},
		{"percent keep", mutate(func(m map[string]any) { m["encoding"].(map[string]any)["keep"] = "%" }), "encoding.keep"},
		{"duplicate parameter", mutate(func(m map[string]any) {
			m["query"] = append(query(m), map[string]any{"name": "port", "value": "1"})
		}), "duplicate"},
		{"unknown variable", mutate(func(m map[string]any) {
			m["query"] = append(query(m), map[string]any{"name": "x", "value": "{nope}"})
		}), "unknown"},
		{"unknown omission", mutate(func(m map[string]any) {
			m["query"] = append(query(m), map[string]any{"name": "x", "value": "1", "omit": []any{"never"}})
		}), "omission"},
		{"event without omission", mutate(func(m map[string]any) {
			m["query"] = append(query(m), map[string]any{"name": "e2", "value": "{event}"})
		}), "requires"},
		{"unclosed template", mutate(func(m map[string]any) {
			m["query"] = append(query(m), map[string]any{"name": "x", "value": "{port"})
		}), "unclosed"},
		{"unknown modifier", mutate(func(m map[string]any) {
			m["query"] = append(query(m), map[string]any{"name": "x", "value": "{port:hex}"})
		}), "modifier"},
		{"info_hash raw", mutate(func(m map[string]any) {
			query(m)[0].(map[string]any)["value"] = "{info_hash:raw}"
		}), "raw"},
		{"without info_hash", mutate(func(m map[string]any) { m["query"] = query(m)[1:] }), "info_hash"},
		{"Host forbidden", mutate(func(m map[string]any) {
			m["headers"] = append(m["headers"].([]any), map[string]any{"name": "host", "value": "x"})
		}), "Host"},
		{"Host without {host}", mutate(func(m map[string]any) {
			m["headers"] = append(m["headers"].([]any), map[string]any{"name": "Host", "value": "{port}"})
		}), "Host"},
		{"duplicate header", mutate(func(m map[string]any) {
			m["headers"] = append(m["headers"].([]any), map[string]any{"name": "user-agent", "value": "x"})
		}), "duplicate"},
		{"negative numwant", mutate(func(m map[string]any) { m["numwant"].(map[string]any)["started"] = -2 }), "numwant"},
		{"missing numwant", mutate(func(m map[string]any) { delete(m["numwant"].(map[string]any), "stopped") }), "numwant"},
		{"extra numwant key", mutate(func(m map[string]any) { m["numwant"].(map[string]any)["paused"] = 1 }), "numwant"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Parse(c.data)
			if err == nil {
				t.Fatal("profile accepted")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("error %q, expected a message containing %q", err, c.want)
			}
		})
	}
}

func TestKeyVariableNeedsKeyOrOmission(t *testing.T) {
	var m map[string]any
	if err := json.Unmarshal(baseJSON(t), &m); err != nil {
		t.Fatal(err)
	}
	delete(m, "key") // the key parameter always uses {key}, without omission
	data, _ := json.Marshal(m)
	if _, err := Parse(data); err == nil || !strings.Contains(err.Error(), "no-key") {
		t.Errorf("error: %v", err)
	}
}

func TestPrefixHex(t *testing.T) {
	p := variant(t, load(t, "qbittorrent-5.3.1"), func(p *Profile) {
		p.PeerID.Prefix = ""
		p.PeerID.PrefixHex = "2d7142" + "3533" + "31302d" // -qB5310-
	})
	e, _ := newEmu(t, p, 1)
	a, err := e.BuildAnnounce(AnnounceParams{Port: 1})
	if err != nil || !strings.HasPrefix(string(a.PeerID), "-qB5310-") {
		t.Errorf("%q %v", a.PeerID, err)
	}
}

func TestNewRequiresDependencies(t *testing.T) {
	if _, err := New(nil, nil, nil, Options{}); err == nil {
		t.Error("New without dependencies accepted")
	}
}

func TestParseTemplate(t *testing.T) {
	tpl, err := parseTemplate("a{x}b{y:raw}")
	if err != nil || len(tpl) != 4 || tpl[1].variable != "x" || !tpl[3].raw {
		t.Fatalf("%+v %v", tpl, err)
	}
	for _, bad := range []string{"}", "{", "{}", "{a{b}", "{:raw}"} {
		if _, err := parseTemplate(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
