package mtproto

import (
	"fmt"

	"github.com/go-faster/errors"
	"go.uber.org/zap"

	"go.mau.fi/mautrix-telegram/pkg/gotd/bin"
	"go.mau.fi/mautrix-telegram/pkg/gotd/mt"
	"go.mau.fi/mautrix-telegram/pkg/gotd/proto"
)

type badMessageError struct {
	Code         int
	NewSalt      int64
	TimeResynced bool
}

const (
	codeMessageIDTooLow     = 16
	codeMessageIDTooHigh    = 17
	codeSeqNoTooLow         = 32
	codeSeqNoTooHigh        = 33
	codeIncorrectServerSalt = 48
)

func (c badMessageError) Error() string {
	description := map[int]string{
		codeMessageIDTooLow:     "msg_id too low",
		codeMessageIDTooHigh:    "msg_id too high",
		codeIncorrectServerSalt: "incorrect server salt",

		18:               "incorrect two lower order msg_id bits",
		19:               "container msg_id is the same as msg_id of a previously received message",
		20:               "message too old",
		codeSeqNoTooLow:  "msg_seqno too low",
		codeSeqNoTooHigh: "msg_seqno too high",
		34:               "even msg_seqno expected, but odd received",
		35:               "odd msg_seqno expected, but even received",
	}[c.Code]
	if description == "" {
		return fmt.Sprintf("bad msg error code %d", c.Code)
	}
	return description
}

func (c *Conn) handleBadMsg(msgID int64, b *bin.Buffer) error {
	now := c.clock.Now()
	id, err := b.PeekID()
	if err != nil {
		return err
	}
	switch id {
	case mt.BadMsgNotificationTypeID:
		var bad mt.BadMsgNotification
		if err := bad.Decode(b); err != nil {
			return err
		}
		var resynced bool
		if !c.hasServerTimeOffset() && (bad.ErrorCode == codeMessageIDTooLow || bad.ErrorCode == codeMessageIDTooHigh) {
			created := proto.MessageID(msgID).Time()
			c.setServerTimeOffset(created.Sub(now))
			c.messageID.Reset()
			c.updateSalt()
			resynced = true
		} else if bad.ErrorCode == codeMessageIDTooHigh || bad.ErrorCode == codeSeqNoTooLow || bad.ErrorCode == codeSeqNoTooHigh {
			badErr := &badMessageError{Code: bad.ErrorCode}
			c.log.Warn("Received unrecoverable bad message notification, reconnecting",
				zap.Int("error_code", bad.ErrorCode),
				zap.Int64("bad_msg_id", bad.BadMsgID),
				zap.Int("bad_msg_seqno", bad.BadMsgSeqno),
			)
			if c.cancel != nil {
				c.cancel(badErr)
				return nil
			}
		}

		c.rpc.NotifyError(bad.BadMsgID, &badMessageError{Code: bad.ErrorCode, TimeResynced: resynced})
		return nil
	case mt.BadServerSaltTypeID:
		var bad mt.BadServerSalt
		if err := bad.Decode(b); err != nil {
			return err
		}

		c.rpc.NotifyError(bad.BadMsgID, &badMessageError{Code: bad.ErrorCode, NewSalt: bad.NewServerSalt})
		return nil
	default:
		return errors.Errorf("unknown type id 0x%d", id)
	}
}
