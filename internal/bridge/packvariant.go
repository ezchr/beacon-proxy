package bridge

import (
	"slices"
	"strings"

	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/protocol/packet"
)

// variantNames splits a union variant: the lower-case names of the on-join servers whose packs it
// holds, comma separated ("" for none).
func variantNames(variant string) []string {
	if variant == "" {
		return nil
	}
	return strings.Split(variant, ",")
}

// variantHas reports whether variant holds the packs of the on-join server name.
func variantHas(variant, name string) bool {
	return slices.ContainsFunc(variantNames(variant), func(v string) bool { return strings.EqualFold(v, name) })
}

// normVariant is variant with only on-join servers, lower case, sorted, each once: every join with
// the same packs shares one union.
func (n *Network) normVariant(variant string) string {
	var out []string
	for _, v := range variantNames(variant) {
		if u := n.unionVariant(v); u != "" && !slices.Contains(out, u) {
			out = append(out, u)
		}
	}
	slices.Sort(out)
	return strings.Join(out, ",")
}

// packsChanged reports whether server has resource packs this client did not get at its login:
// a pack server lists that the packs a join would give this client now (its union) hold in another
// version, or with other content, than the one the client got. Packs only download at a join, so
// it has to join again for them. Only server's own packs count: a change on another server waits
// until the player goes there. A pack the union would not give the client (not downloaded, or
// another server's version of it comes first) never counts, so joining again always ends it.
func (s *switchSession) packsChanged(server string) bool {
	if s.packKeys == nil {
		return false // a stand-in session: no client
	}
	u, err := s.n.buildUnion(s.packsFor)
	if err != nil {
		return false
	}
	now := packKeys(u.packsInfo)
	s.n.mu.Lock()
	var list []protocol.TexturePackInfo
	if c := s.n.content[server]; c != nil && c.PacksInfo != nil {
		list = c.PacksInfo.TexturePacks
	}
	s.n.mu.Unlock()
	for _, t := range list {
		id := t.UUID.String()
		if k, ok := now[id]; ok && k != s.packKeys[id] {
			return true
		}
	}
	return false
}

// packKeys is the packs of a pack list by uuid: uuid -> uuid_version.
func packKeys(pi *packet.ResourcePacksInfo) map[string]string {
	m := map[string]string{}
	if pi != nil {
		for _, t := range pi.TexturePacks {
			m[t.UUID.String()] = t.UUID.String() + "_" + t.Version
		}
	}
	return m
}
