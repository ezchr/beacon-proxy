package scraper

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/df-mc/go-nethernet"
	"github.com/ezchr/beacon-proxy/internal/messaging"
	"github.com/ezchr/beacon-proxy/internal/session"
	"github.com/google/uuid"
	"github.com/pion/webrtc/v4"
	"github.com/sandertv/gophertunnel/minecraft"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"golang.org/x/oauth2"
)

// Featured servers ("experiences", minecraft://joinExperience?experienceId=...) only let in a
// player the gatherings service has assigned to one of their instances. The game does that by
// posting the experience id to gatherings' join/experience AS THE PLAYER, then connecting where
// it answers (see experienceJoin); a connection from an account that skipped the request is turned away
// with "Player '<playfab id>' is not assigned to the server" (ServiceRuntime.PlayerNotAllowed,
// confirmed 2026-09-30 against OneBlock). joinExperience makes that same request with this
// account's own Minecraft services token, so the scrape that follows is the assigned player.

const discoveryURL = "https://client.discovery.minecraft-services.net/api/v1.0/discovery/MinecraftPE/builds/"

// gatheringsURI looks the gatherings service up through service discovery, since Mojang moves
// services between hosts and the game resolves them per build the same way.
func gatheringsURI(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, discoveryURL+protocol.CurrentVersion, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("service discovery: %w", err)
	}
	defer resp.Body.Close()
	var d struct {
		Result struct {
			ServiceEnvironments map[string]map[string]struct {
				ServiceURI string `json:"serviceUri"`
			} `json:"serviceEnvironments"`
		} `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&d); err != nil {
		return "", fmt.Errorf("service discovery: %w", err)
	}
	uri := d.Result.ServiceEnvironments["gatherings"]["prod"].ServiceURI
	if uri == "" {
		return "", fmt.Errorf("service discovery: no gatherings service for build %s", protocol.CurrentVersion)
	}
	return uri, nil
}

// experienceJoin is gatherings' answer to join/experience: where the assigned instance is and
// how to reach it. Since late 2026 the game's own client reaches featured servers only over
// NetherNet: the answer carries networkProtocol "NetherNet_JsonRpc" and a netherNetId (a UUID) in
// place of an address, and the client connects to that id through the JSON-RPC messaging
// signaling service (the same signaling a friend world advertises as PmsgId). Older answers, and
// "Default" ones, carry ipV4Address/port for RakNet.
type experienceJoin struct {
	NetworkProtocol string `json:"networkProtocol"`
	NetherNetID     string `json:"netherNetId"`
	IPv4Address     string `json:"ipV4Address"`
	Port            int    `json:"port"`
	DestinationInfo struct {
		ServerID  string `json:"serverId"`
		WorldName string `json:"worldName"`
	} `json:"destinationInfo"`
}

// address is the RakNet host:port, or "" when the answer has none.
func (j experienceJoin) address() string {
	if j.IPv4Address == "" || j.Port == 0 {
		return ""
	}
	return net.JoinHostPort(j.IPv4Address, strconv.Itoa(j.Port))
}

// jsonRPC reports whether the instance is reached over NetherNet with JSON-RPC signaling.
func (j experienceJoin) jsonRPC() bool {
	return strings.EqualFold(j.NetworkProtocol, "NetherNet_JsonRpc") && j.NetherNetID != ""
}

// joinExperience asks gatherings to place this account in the experience, as the game does
// before every connection, and returns where it was placed.
func joinExperience(ctx context.Context, authSession *session.Session, experienceID string) (experienceJoin, error) {
	uri, err := gatheringsURI(ctx)
	if err != nil {
		return experienceJoin{}, err
	}
	tok, err := authSession.MCToken(ctx)
	if err != nil {
		return experienceJoin{}, fmt.Errorf("minecraft services token: %w", err)
	}
	body, _ := json.Marshal(map[string]string{"experienceId": experienceID})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, uri+"/api/v2.0/join/experience", bytes.NewReader(body))
	if err != nil {
		return experienceJoin{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", tok.AuthorizationHeader)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return experienceJoin{}, fmt.Errorf("join experience: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return experienceJoin{}, fmt.Errorf("join experience: status %d: %s", resp.StatusCode, raw)
	}
	var r struct {
		Result experienceJoin `json:"result"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return experienceJoin{}, fmt.Errorf("join experience: %w: %s", err, raw)
	}
	if !r.Result.jsonRPC() && r.Result.address() == "" {
		return experienceJoin{}, fmt.Errorf("join experience: no way to connect in reply: %s", raw)
	}
	return r.Result, nil
}

// scrapeExperience joins the instance gatherings placed this account in and records its players:
// over NetherNet when the answer says so (as the game does), otherwise over RakNet to the address.
func scrapeExperience(ctx context.Context, j experienceJoin, authSession *session.Session, tokSrc oauth2.TokenSource, seen map[string]bool, out *queueWriter, log *slog.Logger) error {
	if !j.jsonRPC() {
		return scrapeOnce(ctx, j.address(), tokSrc, seen, out, log)
	}
	mcToken, err := authSession.MCToken(ctx)
	if err != nil {
		return fmt.Errorf("minecraft services token: %w", err)
	}
	signalCtx, cancelSignal := context.WithTimeout(ctx, 30*time.Second)
	defer cancelSignal()
	sig, err := (messaging.Dialer{Log: log}).DialContext(signalCtx, mcToken)
	if err != nil {
		return fmt.Errorf("dial messaging signaling: %w", err)
	}
	defer sig.Close()

	dialCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	settings := webrtc.SettingEngine{}
	settings.SetICECredentials(randomICEString(4), randomICEString(24))
	api := webrtc.NewAPI(webrtc.WithSettingEngine(settings))
	dialer := minecraft.Dialer{
		TokenSource:          tokSrc,
		ErrorLog:             log,
		DownloadResourcePack: func(uuid.UUID, string, int, int) bool { return false },
	}
	netherNet := minecraft.NetherNet{
		Signaling: sig,
		Dialer:    nethernet.Dialer{API: api, Log: log, AllowIdentitylessServer: true},
		Log:       log,
	}
	conn, err := dialer.DialContextNetwork(dialCtx, netherNet, j.NetherNetID)
	if err != nil {
		return fmt.Errorf("dial %s over nethernet: %w", j.NetherNetID, err)
	}
	defer conn.Close()

	spawnCtx, cancelSpawn := context.WithTimeout(ctx, 120*time.Second)
	defer cancelSpawn()
	if err := conn.DoSpawnContext(spawnCtx); err != nil {
		return fmt.Errorf("spawn on %s: %w", j.NetherNetID, err)
	}
	source := j.DestinationInfo.WorldName
	if source == "" {
		source = j.DestinationInfo.ServerID
	}
	log.Info("joined experience over nethernet, recording players", "netherNetId", j.NetherNetID, "server", j.DestinationInfo.ServerID)
	return recordPlayerList(ctx, conn, csvField(source), seen, out, log)
}
