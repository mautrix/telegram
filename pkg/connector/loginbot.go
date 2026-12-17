// mautrix-telegram - A Matrix-Telegram puppeting bridge.
// Copyright (C) 2025 Tulir Asokan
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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/rs/zerolog"
	"go.mau.fi/util/l10n"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
)

const (
	LoginStepIDBotToken = "fi.mau.telegram.login.bot_token"
)

var (
	ErrInvalidBotToken   = bridgev2.RespError(mautrix.MInvalidParam.WithMessage("Invalid bot token")).WithLoginErrorKind(mautrix.LoginErrorKindUserInput)
	ErrBotAPIRateLimited = bridgev2.RespError(mautrix.MLimitExceeded.WithMessage("Telegram rate limited the bot token check, please try again later").WithStatus(http.StatusBadRequest)).WithLoginErrorKind(mautrix.LoginErrorKindRemoteLimit)
)

type BotLogin struct {
	*baseLogin
}

func (bl *BotLogin) StartWithOverride(ctx context.Context, override *bridgev2.UserLogin) (*bridgev2.LoginStep, error) {
	meta := override.Metadata.(*UserLoginMetadata)
	if !meta.IsBot {
		return nil, fmt.Errorf("can't re-login to a non-bot account with bot token")
	}
	return bl.Start(ctx)
}

func (bl *BotLogin) Start(ctx context.Context) (*bridgev2.LoginStep, error) {
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeUserInput,
		StepID:       LoginStepIDBotToken,
		Instructions: msgStepBotTokenInstructions.Message(),
		UserInputParams: &bridgev2.LoginUserInputParams{
			Fields: []bridgev2.LoginInputDataField{{
				Type:        bridgev2.LoginInputFieldTypeToken,
				ID:          LoginStepIDBotToken,
				Name:        msgFieldBotTokenName.Message(),
				Pattern:     `^\d+:[A-Za-z0-9_-]{35}$`,
				Placeholder: l10n.Unlocalized("123456:ABC-DEF1234ghIkl-zyx57W2v1u123ew11"),
			}},
		},
	}, nil
}

func (bl *BotLogin) SubmitUserInput(ctx context.Context, input map[string]string) (*bridgev2.LoginStep, error) {
	log := zerolog.Ctx(ctx).With().Str("component", "telegram bot login").Logger()
	ctx = log.WithContext(ctx)

	botToken := input[LoginStepIDBotToken]
	httpClient, err := bl.main.getBotAPIHTTPClient(ctx)
	if err != nil {
		return nil, err
	}
	err = logoutBotAPI(ctx, botToken, httpClient)
	if err != nil {
		log.Err(err).Msg("Failed to log out bot token from bot API")
		return nil, fmt.Errorf("failed to logout from bot API: %w", err)
	}

	err = bl.makeClient(ctx, nil)
	if err != nil {
		return nil, err
	}
	authorization, err := bl.client.Auth().Bot(ctx, botToken)
	if err != nil {
		bl.Cancel()
		return nil, loginRespError(ctx, err)
	}
	return bl.finalizeLogin(ctx, authorization, &UserLoginMetadata{IsBot: true})
}

type botAPIResponse struct {
	OK          bool   `json:"ok"`
	ErrorCode   int    `json:"error_code"`
	Description string `json:"description"`
}

func logoutBotAPI(ctx context.Context, token string, client *http.Client) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.telegram.org/bot"+token+"/logOut", nil)
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		err = urlErr.Err
	}
	if err != nil {
		return fmt.Errorf("failed to prepare request: %w", err)
	}
	resp, err := client.Do(req)
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		err = urlErr.Err
	}
	if err != nil {
		return fmt.Errorf("failed to send request: %w", err)
	}
	var respData botAPIResponse
	err = json.NewDecoder(resp.Body).Decode(&respData)
	_ = resp.Body.Close()
	if err != nil {
		return fmt.Errorf("failed to decode response: %w", err)
	} else if !respData.OK && respData.Description != "Logged out" {
		switch respData.ErrorCode {
		case http.StatusUnauthorized, http.StatusNotFound:
			return fmt.Errorf("%w: response error %d: %s", ErrInvalidBotToken, respData.ErrorCode, respData.Description)
		case http.StatusTooManyRequests:
			return fmt.Errorf("%w: response error %d: %s", ErrBotAPIRateLimited, respData.ErrorCode, respData.Description)
		}
		return fmt.Errorf("response error %d: %s", respData.ErrorCode, respData.Description)
	}
	return nil
}

var _ bridgev2.LoginProcessUserInput = (*BotLogin)(nil)
