// Builds the counter-skipping fixtures in this directory. Loro 1.19 and later
// refuse to import these histories, so this runs against loro-go on Loro
// 1.17.1, commit 170eb81a4a54 (branch jemalloc-v1.17.1 on the
// orjanbruland/loro-go fork):
//
//	go run make_fixtures.go <outdir>
//
// from a module that requires github.com/aholstenson/loro-go at that commit.
// All values, peer IDs and timestamps are synthetic.

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	loro "github.com/aholstenson/loro-go"
)

func m[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

const author, server uint64 = 100, 200

func as(d *loro.LoroDoc, peer uint64, f func(*loro.LoroDoc)) *loro.LoroDoc {
	e := loro.NewLoroDoc()
	m(0, e.SetPeerId(peer))
	m(e.Import(m(d.ExportSnapshot())))
	f(e)
	e.Commit()
	return e
}
func set(d *loro.LoroDoc, k, v string) {
	m(0, d.GetMap(loro.AsContainerId("data")).InsertAny(k, loro.AsStringValue(v)))
}
func ins(d *loro.LoroDoc, at uint32, v string) {
	m(0, d.GetList(loro.AsContainerId("items")).Insert(at, loro.AsStringValue(v)))
}

func main() {
	out := os.Args[1]
	for _, listEdit := range []bool{false, true} {
		name := "counter_skip"
		// Concurrent inserts at one position are ordered by peer, so these two
		// decide whether the bad history replays to another order than the repaired one.
		client, second := uint64(150), uint64(950)
		if listEdit {
			name = "counter_skip_other_content"
		}
		d := as(loro.NewLoroDoc(), author, func(d *loro.LoroDoc) { set(d, "owner", "draft"); ins(d, 0, "one"); ins(d, 1, "two") })
		base := fmt.Sprintf("%d@%d", 2, author)
		d = as(d, client, func(d *loro.LoroDoc) {
			set(d, "a", "client edit")
			if listEdit {
				ins(d, 0, "client item")
			}
		})
		last := int32(0)
		if listEdit {
			last = 1
		}
		d = as(d, server, func(d *loro.LoroDoc) { set(d, "participants", "server") })
		if listEdit {
			d = as(d, second, func(d *loro.LoroDoc) { ins(d, 0, "second item") })
		}
		// The client again, continuing its own counters.
		d = as(d, client, func(d *loro.LoroDoc) { set(d, "owner", "space") })
		d = as(d, 400, func(d *loro.LoroDoc) { set(d, "later", "later edit") })

		var doc map[string]any
		m(0, json.Unmarshal([]byte(d.ExportJsonUpdatesWithoutPeerCompression(loro.NewVersionVector(), d.OplogVv())), &doc))
		for _, c := range doc["changes"].([]any) {
			c := c.(map[string]any)
			if c["id"] == fmt.Sprintf("0@%d", server) {
				fmt.Println(name, "server op deps", c["deps"], "->", base)
				c["deps"] = []any{base}
			}
		}
		bad := loro.NewLoroDoc()
		st := m(bad.ImportJsonUpdates(string(m(json.Marshal(doc)))))
		if st.Pending != nil && len(*st.Pending) > 0 {
			panic("pending")
		}
		w := func(f string, b []byte) { m(0, os.WriteFile(filepath.Join(out, f), b, 0o644)) }
		w(name+".snapshot.bin", m(bad.ExportSnapshot()))
		{
			span := func(p uint64, a, b int32) []byte {
				return m(bad.ExportUpdatesInRange([]loro.IdSpan{{Peer: p, Counter: loro.CounterSpan{Start: a, End: b}}}))
			}
			vv := loro.NewVersionVector()
			vv.SetEnd(loro.Id{Peer: author, Counter: 3})
			vv.SetEnd(loro.Id{Peer: client, Counter: last + 1})
			vv.SetEnd(loro.Id{Peer: server, Counter: 1})
			if listEdit {
				vv.SetEnd(loro.Id{Peer: second, Counter: 1})
			}
			w(name+".base.bin", m(m(bad.ForkAt(bad.VvToFrontiers(vv))).ExportSnapshot()))
			w(name+".update1.bin", span(client, last+1, last+2))
			w(name+".update2.bin", span(400, 0, 1))
		}
	}
}
