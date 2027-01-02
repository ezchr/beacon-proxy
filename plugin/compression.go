package plugin

import "github.com/sandertv/gophertunnel/minecraft/protocol/packet"

// Beacon's connections to plugins are not compressed. Not every gophertunnel knows that choice
// until it is told.
func init() { packet.RegisterCompression(packet.NopCompression) }
