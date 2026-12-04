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

package connector

import (
	"testing"

	"go.mau.fi/mautrix-telegram/pkg/gotd/tg"
)

func TestInTopicOfPrivateChat(t *testing.T) {
	inTopic := &tg.Message{ReplyTo: &tg.MessageReplyHeader{ForumTopic: true, ReplyToMsgID: 17291}}
	replyInTopic := &tg.Message{ReplyTo: &tg.MessageReplyHeader{ForumTopic: true, ReplyToMsgID: 17300, ReplyToTopID: 17291}}
	plainReply := &tg.Message{ReplyTo: &tg.MessageReplyHeader{ReplyToMsgID: 12}}
	plain := &tg.Message{}
	user := &tg.InputPeerUser{UserID: 7}
	channel := &tg.InputPeerChannel{ChannelID: 9}

	for _, tc := range []struct {
		name  string
		peer  tg.InputPeerClass
		topic int
		msg   *tg.Message
		want  bool
	}{
		{"a topic's message in the private chat's history", user, 0, inTopic, true},
		{"a reply inside a topic", user, 0, replyInTopic, true},
		{"a plain message of the private chat", user, 0, plain, false},
		{"a reply outside any topic", user, 0, plainReply, false},
		{"the topic's own history", user, 17291, inTopic, false},
		{"a channel, whose topics are fetched apart", channel, 0, inTopic, false},
	} {
		if got := inTopicOfPrivateChat(tc.peer, tc.topic, tc.msg); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
	if got := rawGetTopicID(replyInTopic.ReplyTo); got != 17291 {
		t.Errorf("topic of a reply inside a topic: got %d, want 17291", got)
	}
}
