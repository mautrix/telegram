// mautrix-telegram - A Matrix-Telegram puppeting bridge.
// Copyright (C) 2024 Sumner Evans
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
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/l10n"
	"go.mau.fi/util/ptr"
	"go.mau.fi/zerozap"
	"go.uber.org/zap"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"

	"go.mau.fi/mautrix-telegram/pkg/connector/humanise"
	"go.mau.fi/mautrix-telegram/pkg/connector/ids"
	"go.mau.fi/mautrix-telegram/pkg/gotd/telegram"
	"go.mau.fi/mautrix-telegram/pkg/gotd/telegram/auth"
	"go.mau.fi/mautrix-telegram/pkg/gotd/telegram/updates"
	"go.mau.fi/mautrix-telegram/pkg/gotd/tg"
	"go.mau.fi/mautrix-telegram/pkg/gotd/tgerr"
)

const (
	LoginFlowIDPhone    = "phone"
	LoginFlowIDQR       = "qr"
	LoginFlowIDBotToken = "bot"
	LoginFlowIDManual   = "manual"

	LoginStepIDComplete = "fi.mau.telegram.login.complete"
)

var (
	ErrInvalidPassword = bridgev2.RespError{
		ErrCode:        "FI.MAU.TELEGRAM.INVALID_PASSWORD",
		Err:            "Invalid password",
		StatusCode:     http.StatusBadRequest,
		LoginErrorKind: mautrix.LoginErrorKindUserInput,
	}
	ErrPhoneCodeInvalid = bridgev2.RespError{
		ErrCode:        "FI.MAU.TELEGRAM.PHONE_CODE_INVALID",
		Err:            "Invalid phone code",
		StatusCode:     http.StatusBadRequest,
		LoginErrorKind: mautrix.LoginErrorKindUserInput,
	}
	ErrSignUpNotSupported = bridgev2.RespError{
		ErrCode:        "FI.MAU.TELEGRAM.SIGN_UP_NOT_SUPPORTED",
		Err:            "New account creation is not supported",
		StatusCode:     http.StatusBadRequest,
		LoginErrorKind: mautrix.LoginErrorKindUserAccount,
	}
	ErrLoginEmailRequired = bridgev2.RespError{
		ErrCode:        "FI.MAU.TELEGRAM.LOGIN_EMAIL_REQUIRED",
		Err:            "Telegram requires setting up a login email, please log in with a QR code instead",
		StatusCode:     http.StatusBadRequest,
		LoginErrorKind: mautrix.LoginErrorKindUnsupported,
	}
	ErrPhoneNumberNotProvided = bridgev2.RespError{
		ErrCode:        "FI.MAU.TELEGRAM.PHONE_NUMBER_NOT_PROVIDED",
		Err:            "Phone number not provided",
		StatusCode:     http.StatusBadRequest,
		LoginErrorKind: mautrix.LoginErrorKindUserInput,
	}
	ErrPasswordNotProvided = bridgev2.RespError{
		ErrCode:        "FI.MAU.TELEGRAM.PASSWORD_NOT_PROVIDED",
		Err:            "Password not provided",
		StatusCode:     http.StatusBadRequest,
		LoginErrorKind: mautrix.LoginErrorKindUserInput,
	}
	ErrLoginTimedOut = bridgev2.ErrLoginTimedOut.WithMessage("The login process timed out, please start over")
)

func loginRespError(ctx context.Context, err error) error {
	mapped := telegramRespError(ctx, err)
	if respErr, ok := mapped.(bridgev2.RespError); ok {
		if tgErr, ok := tgerr.As(err); ok {
			return respErr.WithLoginErrorKind(loginErrorKind(tgErr))
		}
	}
	return mapped
}

func telegramRespError(ctx context.Context, err error) error {
	tgErr, ok := tgerr.As(err)
	if !ok {
		return err
	}
	zerolog.Ctx(ctx).Err(err).Msg("Telegram request failed")
	var mapped bridgev2.RespError
	switch {
	case isFloodError(tgErr):
		mapped = bridgev2.RespError(mautrix.MLimitExceeded.WithMessage(humanise.Error(err)).WithStatus(http.StatusBadRequest))
	case tgErr.Code >= 400 && tgErr.Code < 500:
		statusCode := http.StatusBadRequest
		if tgErr.Code == http.StatusForbidden {
			statusCode = http.StatusForbidden
		}
		mapped = bridgev2.RespError{
			ErrCode:    "FI.MAU.TELEGRAM." + tgErr.Type,
			Err:        humanise.Error(err),
			StatusCode: statusCode,
		}
	default:
		mapped = bridgev2.RespError(mautrix.MUnknown.WithMessage("Telegram returned an internal error"))
	}
	return mapped.WithInternalError(err)
}

func isFloodError(tgErr *tgerr.Error) bool {
	return (tgErr.Code == 420 && tgErr.Type != tg.ErrFrozenMethodInvalid) || strings.HasSuffix(tgErr.Type, "_FLOOD")
}

func loginErrorKind(tgErr *tgerr.Error) mautrix.LoginErrorKind {
	if isFloodError(tgErr) {
		return mautrix.LoginErrorKindRemoteLimit
	}
	switch tgErr.Type {
	case "PHONE_NUMBER_INVALID", "PHONE_CODE_INVALID", "PHONE_CODE_EMPTY", "PHONE_CODE_EXPIRED",
		"PASSWORD_HASH_INVALID", "ACCESS_TOKEN_INVALID", "ACCESS_TOKEN_EXPIRED":
		return mautrix.LoginErrorKindUserInput
	case "PHONE_NUMBER_BANNED", "PHONE_NUMBER_UNOCCUPIED", "USER_DEACTIVATED", "USER_DEACTIVATED_BAN",
		tg.ErrFrozenMethodInvalid:
		return mautrix.LoginErrorKindUserAccount
	default:
		return ""
	}
}

func loginContextError(ctx context.Context) error {
	if errors.Is(context.Cause(ctx), ErrLoginTimeout) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return ErrLoginTimedOut
	}
	return ctx.Err()
}

func (tc *TelegramConnector) GetLoginFlows() []bridgev2.LoginFlow {
	return []bridgev2.LoginFlow{
		{
			Name:        msgFlowPhoneName.Message(),
			Description: msgFlowPhoneDescription.Message(),
			ID:          LoginFlowIDPhone,
		},
		{
			Name:        msgFlowQRName.Message(),
			Description: msgFlowQRDescription.Message(),
			ID:          LoginFlowIDQR,
		},
		{
			Name:        msgFlowBotName.Message(),
			Description: msgFlowBotDescription.Message(),
			ID:          LoginFlowIDBotToken,
		},
		{
			Name:        msgFlowManualName.Message(),
			Description: msgFlowManualDescription.Message(),
			ID:          LoginFlowIDManual,
		},
	}
}

func (tc *TelegramConnector) CreateLogin(ctx context.Context, user *bridgev2.User, flowID string) (bridgev2.LoginProcess, error) {
	bl := &baseLogin{
		user:   user,
		main:   tc,
		flowID: flowID,
	}
	switch flowID {
	case LoginFlowIDBotToken:
		return &BotLogin{baseLogin: bl}, nil
	case LoginFlowIDPhone:
		return &PhoneLogin{baseLogin: bl}, nil
	case LoginFlowIDQR:
		return &QRLogin{baseLogin: bl}, nil
	case LoginFlowIDManual:
		return &ManualLogin{baseLogin: bl}, nil
	default:
		return nil, fmt.Errorf("%w: %s", bridgev2.ErrInvalidLoginFlowID, flowID)
	}
}

type baseLogin struct {
	user    *bridgev2.User
	main    *TelegramConnector
	session UserLoginSession
	client  *telegram.Client
	ctx     context.Context
	cancel  context.CancelFunc
	flowID  string
}

func (bl *baseLogin) Cancel() {
	if bl.cancel != nil {
		bl.cancel()
	}
}

func (bl *baseLogin) makeClient(ctx context.Context, dispatcher *tg.UpdateDispatcher) error {
	log := zerolog.Ctx(ctx)
	zaplog := zap.New(zerozap.NewWithLevels(*log, zapLevelMap))
	if dispatcher == nil {
		dispatcher = ptr.Ptr(tg.NewUpdateDispatcher())
	}
	resolver, err := bl.main.newProxyResolver("login")
	if err != nil {
		return err
	}
	bl.client = telegram.NewClient(bl.main.Config.APIID, bl.main.Config.APIHash, telegram.Options{
		Resolver:             resolver,
		CustomSessionStorage: &bl.session,
		Logger:               zaplog,
		Device:               bl.main.deviceConfig(),
		UpdateHandler: updates.New(updates.Config{
			Handler: dispatcher,
			Logger:  zaplog.Named("login_update_manager"),
		}),
		NoUpdates: true,
		DCList:    bl.main.Config.DCList(),
	})

	bl.ctx, bl.cancel = context.WithTimeoutCause(log.WithContext(bl.main.Bridge.BackgroundCtx), LoginTimeout, ErrLoginTimeout)
	connectResult := NewFuture[error]()
	go func() {
		err := bl.client.Run(bl.ctx, func(ctx context.Context) error {
			connectResult.Set(nil)
			<-ctx.Done()
			return ctx.Err()
		})
		connectResult.Set(err)
		if err != nil && !errors.Is(err, bl.ctx.Err()) {
			log.Err(err).Msg("Login client exited with error")
		}
	}()

	log.Debug().Msg("Waiting for client to connect")
	connErr, ctxErr := connectResult.Get(ctx)
	if connErr != nil {
		bl.Cancel()
		return loginRespError(ctx, fmt.Errorf("failed to connect to Telegram: %w", connErr))
	} else if ctxErr != nil {
		bl.Cancel()
		return ctxErr
	}
	return nil
}

var passwordLoginStep = &bridgev2.LoginStep{
	Type:         bridgev2.LoginStepTypeUserInput,
	StepID:       LoginStepIDPassword,
	Instructions: msgStepPasswordInstructions.Message(),
	UserInputParams: &bridgev2.LoginUserInputParams{
		Fields: []bridgev2.LoginInputDataField{{
			Type:           bridgev2.LoginInputFieldTypePassword,
			ID:             LoginStepIDPassword,
			Name:           msgFieldPasswordName.Message(),
			AutofillDomain: "telegram.org",
		}},
	},
}

var passwordIncorrectLoginStep = &bridgev2.LoginStep{
	Type:         bridgev2.LoginStepTypeUserInput,
	StepID:       LoginStepIDPasswordIncorrect,
	Instructions: msgStepPasswordIncorrectInstructions.Message(),
	UserInputParams: &bridgev2.LoginUserInputParams{
		Fields: []bridgev2.LoginInputDataField{{
			Type:           bridgev2.LoginInputFieldTypePassword,
			ID:             LoginStepIDPassword,
			Name:           msgFieldPasswordName.Message(),
			AutofillDomain: "telegram.org",
		}},
	},
}

func (bl *baseLogin) submitPassword(ctx context.Context, password, loginPhone string) (*bridgev2.LoginStep, error) {
	if bl.client == nil {
		return nil, fmt.Errorf("unexpected state: client is nil when submitting password")
	} else if password == "" {
		return nil, ErrPasswordNotProvided
	}
	authorization, err := bl.client.Auth().Password(ctx, password)
	if err != nil {
		if errors.Is(err, auth.ErrPasswordInvalid) {
			return passwordIncorrectLoginStep, nil
		}
		bl.Cancel()
		return nil, loginRespError(ctx, fmt.Errorf("failed to submit password: %w", err))
	}
	return bl.finalizeLogin(ctx, authorization, &UserLoginMetadata{LoginPhone: loginPhone})
}

func (bl *baseLogin) finalizeLogin(
	ctx context.Context,
	authorization *tg.AuthAuthorization,
	metadata *UserLoginMetadata,
) (*bridgev2.LoginStep, error) {
	var self *tg.User
	if authorization != nil {
		self, _ = authorization.User.AsNotEmpty()
	}
	if self == nil {
		var err error
		self, err = bl.client.Self(ctx)
		if err != nil {
			bl.Cancel()
			return nil, loginRespError(ctx, fmt.Errorf("failed to get self: %w", err))
		}
	}
	bl.Cancel()
	if metadata == nil {
		metadata = &UserLoginMetadata{}
	}
	metadata.Session = bl.session
	metadata.LoginMethod = bl.flowID
	profile, name := bl.main.userToRemoteProfile(self, nil, nil)
	userLoginID := ids.MakeUserLoginID(self.ID)
	ul, err := bl.user.NewLogin(ctx, &database.UserLogin{
		ID:            userLoginID,
		Metadata:      metadata,
		RemoteProfile: profile,
		RemoteName:    name,
	}, &bridgev2.NewLoginParams{
		DeleteOnConflict: true,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to save new login: %w", err)
	}
	client := ul.Client.(*TelegramClient)
	client.isNewLogin = true
	client.Connect(ul.Log.WithContext(bl.main.Bridge.BackgroundCtx))

	bgCtx := ul.Log.WithContext(bl.main.Bridge.BackgroundCtx)
	go func() {
		if metadata.IsBot {
			return
		}
		log := ul.Log.With().Str("action", "post-login sync").Logger()
		err := client.clientInitialized.Wait(bgCtx)
		if err != nil {
			log.Err(err).Msg("Failed to wait for client init to sync chats after login")
		} else if client.clientDone.IsSet() {
			log.Warn().Msg("Client is already done after login, skipping chat sync")
		} else if err = client.syncChats(log.WithContext(client.clientCtx), 0, true, false); err != nil {
			log.Err(err).Msg("Failed to sync chats")
		}
	}()

	go func() {
		if metadata.IsBot {
			return
		}
		if !bl.main.Config.Takeout.BackwardBackfill && !bl.main.Config.Takeout.ForwardBackfill && !bl.main.Config.Takeout.DialogSync {
			return
		}
		log := ul.Log.With().Str("component", "post-login takeout").Logger()
		client.takeoutLock.Lock()
		defer client.takeoutLock.Unlock()
		err := client.clientInitialized.Wait(bgCtx)
		if err != nil {
			log.Err(err).Msg("Failed to wait for client init to start takeout")
		} else if client.clientDone.IsSet() {
			log.Warn().Msg("Client is already done after login, skipping takeout")
		} else if _, err = client.getTakeoutID(bgCtx); err != nil {
			log.Err(err).Msg("Failed to get takeout")
		} else if client.stopTakeoutTimer == nil {
			client.stopTakeoutTimer = time.AfterFunc(max(time.Hour, time.Duration(client.main.Bridge.Config.Backfill.Queue.BatchDelay*2)), sync.OnceFunc(func() {
				err := client.stopTakeout(bgCtx)
				if err != nil {
					log.Err(err).Msg("Error stopping takeout in timer started after login")
				}
			}))
		} else {
			client.stopTakeoutTimer.Reset(max(time.Hour, time.Duration(client.main.Bridge.Config.Backfill.Queue.BatchDelay*2)))
		}
	}()

	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeComplete,
		StepID:       LoginStepIDComplete,
		Instructions: msgStepCompleteInstructions.Render(l10n.Params{"name": ul.RemoteName, "id": self.ID}),
		CompleteParams: &bridgev2.LoginCompleteParams{
			UserLoginID: ul.ID,
			UserLogin:   ul,
		},
	}, nil
}
