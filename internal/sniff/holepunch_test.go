package sniff

import (
	"bufio"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	pp "github.com/anacrolix/torrent/peer_protocol"
	utHolepunch "github.com/anacrolix/torrent/peer_protocol/ut-holepunch"
	"github.com/stretchr/testify/require"
)

// rawPeer is a peer that sends a client whatever the test has it send.
type rawPeer struct {
	t       *testing.T
	conn    net.Conn
	decoder pp.Decoder
	// holepunchID is the ID the client takes ut_holepunch messages under.
	holepunchID pp.ExtensionNumber
}

// dialRaw connects to n as a peer of h and reads n's extended handshake,
// sending none.
func dialRaw(t *testing.T, n *Network, h Hash) *rawPeer {
	t.Helper()
	addr := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(n.Port()))
	conn, err := net.DialTimeout("tcp", addr.String(), 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))
	ih := metainfo.Hash(h)
	_, err = pp.Handshake(t.Context(), conn, &ih, [20]byte{1}, pp.NewPeerExtensionBytes(pp.ExtensionBitLtep))
	require.NoError(t, err)
	p := &rawPeer{t: t, conn: conn, decoder: pp.Decoder{R: bufio.NewReader(conn), MaxLength: 1 << 18}}
	var hs pp.ExtendedHandshakeMessage
	require.NoError(t, bencode.Unmarshal(p.readExtended(pp.HandshakeExtendedID), &hs))
	p.holepunchID = hs.M[utHolepunch.ExtensionName]
	require.NotZero(t, p.holepunchID, "the client takes ut_holepunch messages")
	return p
}

// readExtended returns the payload of the next extended message under id,
// skipping every other message.
func (p *rawPeer) readExtended(id pp.ExtensionNumber) []byte {
	p.t.Helper()
	for {
		var m pp.Message
		require.NoError(p.t, p.decoder.Decode(&m), "the client keeps the connection")
		if !m.Keepalive && m.Type == pp.Extended && m.ExtendedID == id {
			return m.ExtendedPayload
		}
	}
}

func (p *rawPeer) writeExtended(id pp.ExtensionNumber, payload []byte) {
	p.t.Helper()
	_, err := p.conn.Write(pp.Message{Type: pp.Extended, ExtendedID: id, ExtendedPayload: payload}.MustMarshalBinary())
	require.NoError(p.t, err)
}

// handshake announces the extensions of m and a port other than the one
// holepunch names.
func (p *rawPeer) handshake(m map[pp.ExtensionName]pp.ExtensionNumber) {
	p.t.Helper()
	b, err := bencode.Marshal(pp.ExtendedHandshakeMessage{M: m, Port: 1})
	require.NoError(p.t, err)
	p.writeExtended(pp.HandshakeExtendedID, b)
}

func (p *rawPeer) holepunch(kind utHolepunch.MsgType) {
	p.t.Helper()
	m := utHolepunch.Msg{MsgType: kind, AddrPort: netip.MustParseAddrPort("127.0.0.1:2")}
	b, err := m.MarshalBinary()
	require.NoError(p.t, err)
	p.writeExtended(p.holepunchID, b)
}

// A panic on the client's read loop ends the process, and the test binary
// with it.
func TestHolepunchFromPeerWithoutTheExtension(t *testing.T) {
	for _, kind := range []utHolepunch.MsgType{utHolepunch.Rendezvous, utHolepunch.Connect, utHolepunch.Error} {
		for name, announce := range map[string]func(*rawPeer){
			"no extended handshake": func(*rawPeer) {},
			"not announced": func(p *rawPeer) {
				p.handshake(map[pp.ExtensionName]pp.ExtensionNumber{pp.ExtensionNameMetadata: 1})
			},
		} {
			t.Run(kind.String()+", "+name, func(t *testing.T) {
				n := started(t, NetworkConfig{Port: freePort(t), Passive: true}, [20]byte{})
				h := Hash{1}
				_, added := n.client.AddTorrentOpt(torrent.AddTorrentOpts{InfoHash: metainfo.Hash(h)})
				require.True(t, added)
				p := dialRaw(t, n, h)

				announce(p)
				p.holepunch(kind)

				const replyID = 7
				p.handshake(map[pp.ExtensionName]pp.ExtensionNumber{utHolepunch.ExtensionName: replyID})
				p.holepunch(utHolepunch.Rendezvous)
				var reply utHolepunch.Msg
				require.NoError(t, reply.UnmarshalBinary(p.readExtended(replyID)))
				require.Equal(t, utHolepunch.Error, reply.MsgType, "the client is not connected to the target")
			})
		}
	}
}
