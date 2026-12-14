package bot

import (
	"context"
	"os"
	"time"

	"github.com/celestix/gotgproto"
	"github.com/celestix/gotgproto/dispatcher"
	"github.com/celestix/gotgproto/ext"
	"github.com/celestix/gotgproto/sessionMaker"
	"github.com/charmbracelet/log"
	"github.com/gotd/td/tg"
	"github.com/krau/SaveAny-Bot/client/bot/handlers"
	"github.com/krau/SaveAny-Bot/client/middleware"
	"github.com/krau/SaveAny-Bot/common/i18n"
	"github.com/krau/SaveAny-Bot/common/msgedit"
	"github.com/krau/SaveAny-Bot/common/utils/tgutil"
	"github.com/krau/SaveAny-Bot/config"
	"github.com/krau/SaveAny-Bot/database"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

var ectx *ext.Context
var editPool *msgedit.Pool

func Close() {
	if editPool != nil {
		if !editPool.Close(3 * time.Second) {
			log.FromContext(ectx).Warn("Message edit shutdown timed out")
		}
	}
}

func ExtContext() *ext.Context {
	return ectx
}

func Init(ctx context.Context) <-chan struct{} {
	log.FromContext(ctx).Info("Initializing Bot...")
	editPool = msgedit.New(ctx, 2, 1024, func(runCtx context.Context, chat int64, req *tg.MessagesEditMessageRequest) error {
		workerCtx := ext.NewContext(runCtx, ectx.Raw, ectx.PeerStorage, ectx.Self, ectx.Sender, nil, true)
		_, err := workerCtx.EditMessage(chat, req)
		return err
	})
	ctx = tgutil.WithEditor(ctx, editPool)
	resultChan := make(chan struct {
		client *gotgproto.Client
		err    error
	})
	shouldRestart := make(chan struct{})

	go func() {
		resolver, err := tgutil.NewConfigProxyResolver()
		if err != nil {
			resultChan <- struct {
				client *gotgproto.Client
				err    error
			}{nil, err}
			return
		}
		// Route SDK diagnostics through the existing daily stdout log.
		sdkLogger := zap.New(zapcore.NewCore(
			zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()),
			zapcore.AddSync(os.Stdout), zap.DebugLevel,
		)).Named("telegram-sdk")
		client, err := gotgproto.NewClient(
			config.C().Telegram.AppID,
			config.C().Telegram.AppHash,
			gotgproto.ClientTypeBot(config.C().Telegram.Token),
			&gotgproto.ClientOpts{
				AckBatchSize: 8,
				Logger:       sdkLogger,
				RunMiddleware: func(run func(context.Context, func(context.Context) error) error, runCtx context.Context, f func(context.Context) error) error {
					err := run(runCtx, f)
					if runCtx.Err() == nil {
						sdkLogger.Error("Telegram client run exited", zap.Error(err))
					} else {
						sdkLogger.Info("Telegram client run stopped", zap.Error(err))
					}
					return err
				},
				Session:          sessionMaker.SqlSession(database.GetDialect(config.C().DB.Session)),
				DisableCopyright: true,
				Middlewares:      middleware.NewBotMiddlewares(ctx, 5*time.Minute),
				Resolver:         resolver,
				Context:          ctx,
				MaxRetries:       config.C().Telegram.RpcRetry,
				AutoFetchReply:   true,
				ErrorHandler: func(ctx *ext.Context, u *ext.Update, s string) error {
					if s == "SAVEANTBOT-RESTART" {
						shouldRestart <- struct{}{}
						return dispatcher.EndGroups
					}
					log.FromContext(ctx).Errorf("unhandled error: %s", s)
					return dispatcher.EndGroups
				},
			},
		)
		if err != nil {
			resultChan <- struct {
				client *gotgproto.Client
				err    error
			}{nil, err}
			return
		}
		commands := make([]tg.BotCommand, 0, len(handlers.CommandHandlers))
		for _, info := range handlers.CommandHandlers {
			commands = append(commands, tg.BotCommand{Command: info.Cmd, Description: i18n.T(info.Desc)})
		}
		_, err = client.API().BotsSetBotCommands(ctx, &tg.BotsSetBotCommandsRequest{
			Scope:    &tg.BotCommandScopeDefault{},
			Commands: commands,
		})
		resultChan <- struct {
			client *gotgproto.Client
			err    error
		}{client, err}
	}()

	select {
	case <-ctx.Done():
		log.FromContext(ctx).Errorf("Bot initialization cancelled: %s", ctx.Err())
	case result := <-resultChan:
		if result.err != nil {
			log.FromContext(ctx).Fatalf("Failed to initialize Bot: %s", result.err)
		}
		ectx = result.client.CreateContext()
		handlers.Register(result.client.Dispatcher, ectx)
		log.FromContext(ctx).Info("Bot initialization completed.")
	}
	return shouldRestart
}
