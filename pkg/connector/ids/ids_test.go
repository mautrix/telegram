// mautrix-telegram - A Matrix-Telegram puppeting bridge.
// Copyright (C) 2026 Tulir Asokan
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package ids

import (
	"testing"

	"maunium.net/go/mautrix/bridgev2/networkid"

	"go.mau.fi/mautrix-telegram/pkg/gotd/tg"
)

func TestPortalKeyOfTopics(t *testing.T) {
	const receiver = networkid.UserLoginID("42")
	for _, tc := range []struct {
		name  string
		peer  tg.PeerClass
		topic int
		want  networkid.PortalKey
	}{
		{"private chat", &tg.PeerUser{UserID: 7}, 0, networkid.PortalKey{ID: "user:7", Receiver: receiver}},
		{"topic of a private chat with a bot", &tg.PeerUser{UserID: 7}, 17291, networkid.PortalKey{ID: "user:7:17291", Receiver: receiver}},
		{"small group, which has no topics", &tg.PeerChat{ChatID: 8}, 5, networkid.PortalKey{ID: "chat:8", Receiver: receiver}},
		{"channel", &tg.PeerChannel{ChannelID: 9}, 0, networkid.PortalKey{ID: "channel:9"}},
		{"forum topic", &tg.PeerChannel{ChannelID: 9}, 5, networkid.PortalKey{ID: "channel:9:5"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := InternalPeerToPortalKey(tc.peer, tc.topic, receiver)
			if got != tc.want {
				t.Fatalf("portal key: got %+v, want %+v", got, tc.want)
			}
			_, _, topic, err := ParsePortalID(got.ID)
			if err != nil {
				t.Fatalf("parse %q: %v", got.ID, err)
			}
			wantTopic := tc.topic
			if _, isChat := tc.peer.(*tg.PeerChat); isChat {
				wantTopic = 0
			}
			if topic != wantTopic {
				t.Errorf("topic of %q: got %d, want %d", got.ID, topic, wantTopic)
			}
		})
	}
}
