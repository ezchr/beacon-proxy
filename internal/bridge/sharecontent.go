package bridge

import (
	"crypto/sha256"
)

// shareContent makes c's block and item definitions use one copy of every value the servers'
// cached content has in common. Servers with the same add-ons send the same megabytes of
// definitions, which decode to tens of MB of maps for each server. Nothing changes these values
// after this (the union copies what it renumbers), so they can be shared. n.mu held, or before
// serving.
func (n *Network) shareContent(c *serverContent) {
	if n.shared == nil || len(n.shared) > 1<<20 {
		n.shared = map[[16]byte]any{}
	}
	if c.StartGame != nil {
		for i := range c.StartGame.Blocks {
			b := &c.StartGame.Blocks[i]
			b.Name = n.shareString(b.Name)
			b.Properties = n.shareMap(b.Properties)
		}
	}
	if c.Items != nil {
		for i := range c.Items.Items {
			it := &c.Items.Items[i]
			it.Name = n.shareString(it.Name)
			it.Data = n.shareMap(it.Data)
		}
	}
}

func (n *Network) shareString(s string) string {
	v, _ := n.share(s)
	return v.(string)
}

func (n *Network) shareMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	v, _ := n.share(m)
	return v.(map[string]any)
}

// share returns the one copy of v, an NBT value, and the key it is kept under. The parts of v are
// shared first, so two values are equal exactly when the keys of their parts are.
func (n *Network) share(v any) (any, [16]byte) {
	var buf []byte
	switch t := v.(type) {
	case map[string]any:
		// Built anew with the shared keys: replacing a value keeps the map's own key string.
		out := make(map[string]any, len(t))
		keys := make(map[string]any, len(t))
		for k, x := range t {
			y, h := n.share(x)
			out[n.shareString(k)] = y
			keys[k] = string(h[:])
		}
		v, buf = out, appendKeyValue([]byte{'m'}, keys)
	case []any:
		buf = append(buf, 'l')
		out := make([]any, len(t))
		for i, x := range t {
			y, h := n.share(x)
			out[i] = y
			buf = append(buf, h[:]...)
		}
		v = out
	case string:
		buf = append(append(buf, 's'), t...)
	default:
		return v, key16(appendKeyValue(buf, v)) // numbers: nothing to share, typed in the key
	}
	k := key16(buf)
	if old, ok := n.shared[k]; ok {
		return old, k
	}
	n.shared[k] = v
	return v, k
}

func key16(b []byte) (k [16]byte) {
	sum := sha256.Sum256(b)
	copy(k[:], sum[:])
	return k
}
