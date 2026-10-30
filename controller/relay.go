package controller

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	perfmetrics "github.com/QuantumNous/new-api/pkg/perf_metrics"
	"github.com/QuantumNous/new-api/relay"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/service"
	gateway "github.com/QuantumNous/new-api/service/gateway"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/types"

	"github.com/bytedance/gopkg/util/gopool"
	"github.com/samber/lo"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

func relayHandler(c *gin.Context, info *relaycommon.RelayInfo) *types.NewAPIError {
	var err *types.NewAPIError
	switch info.RelayMode {
	case relayconstant.RelayModeImagesGenerations, relayconstant.RelayModeImagesEdits:
		err = relay.ImageHelper(c, info)
	case relayconstant.RelayModeAudioSpeech:
		fallthrough
	case relayconstant.RelayModeAudioTranslation:
		fallthrough
	case relayconstant.RelayModeAudioTranscription:
		err = relay.AudioHelper(c, info)
	case relayconstant.RelayModeRerank:
		err = relay.RerankHelper(c, info)
	case relayconstant.RelayModeEmbeddings:
		err = relay.EmbeddingHelper(c, info)
	case relayconstant.RelayModeResponses, relayconstant.RelayModeResponsesCompact:
		err = relay.ResponsesHelper(c, info)
	default:
		err = relay.TextHelper(c, info)
	}
	return err
}

func geminiRelayHandler(c *gin.Context, info *relaycommon.RelayInfo) *types.NewAPIError {
	var err *types.NewAPIError
	if strings.Contains(c.Request.URL.Path, "embed") {
		err = relay.GeminiEmbeddingHandler(c, info)
	} else {
		err = relay.GeminiHelper(c, info)
	}
	return err
}

func Relay(c *gin.Context, relayFormat types.RelayFormat) {

	requestId := c.GetString(common.RequestIdKey)
	//group := common.GetContextKeyString(c, constant.ContextKeyUsingGroup)
	//originalModel := common.GetContextKeyString(c, constant.ContextKeyOriginalModel)

	var (
		newAPIError *types.NewAPIError
		ws          *websocket.Conn
	)

	if relayFormat == types.RelayFormatOpenAIRealtime {
		var err error
		ws, err = upgrader.Upgrade(c.Writer, c.Request, nil)
		if err != nil {
			helper.WssError(c, ws, types.NewError(err, types.ErrorCodeGetChannelFailed, types.ErrOptionWithSkipRetry()).ToOpenAIError())
			return
		}
		defer ws.Close()
	}

	defer func() {
		if newAPIError != nil {
			logger.LogError(c, fmt.Sprintf("relay error: %s", common.LocalLogPreview(newAPIError.Error())))
			newAPIError.SetMessage(common.MessageWithRequestId(newAPIError.Error(), requestId))
			switch relayFormat {
			case types.RelayFormatOpenAIRealtime:
				helper.WssError(c, ws, newAPIError.ToOpenAIError())
			case types.RelayFormatClaude:
				c.JSON(newAPIError.StatusCode, gin.H{
					"type":  "error",
					"error": newAPIError.ToClaudeError(),
				})
			default:
				c.JSON(newAPIError.StatusCode, gin.H{
					"error": newAPIError.ToOpenAIError(),
				})
			}
		}
	}()

	request, err := helper.GetAndValidateRequest(c, relayFormat)
	if err != nil {
		// Map "request body too large" to 413 so clients can handle it correctly
		if common.IsRequestBodyTooLargeError(err) || errors.Is(err, common.ErrRequestBodyTooLarge) {
			newAPIError = types.NewErrorWithStatusCode(err, types.ErrorCodeReadRequestBodyFailed, http.StatusRequestEntityTooLarge, types.ErrOptionWithSkipRetry())
		} else {
			newAPIError = types.NewError(err, types.ErrorCodeInvalidRequest)
		}
		return
	}

	relayInfo, err := relaycommon.GenRelayInfo(c, relayFormat, request, ws)
	if err != nil {
		newAPIError = types.NewError(err, types.ErrorCodeGenRelayInfoFailed)
		return
	}

	needSensitiveCheck := setting.ShouldCheckPromptSensitive()
	needCountToken := constant.CountToken
	// Avoid building huge CombineText (strings.Join) when token counting and sensitive check are both disabled.
	var meta *types.TokenCountMeta
	if needSensitiveCheck || needCountToken {
		meta = request.GetTokenCountMeta()
	} else {
		meta = fastTokenCountMetaForPricing(request)
	}

	if needSensitiveCheck && meta != nil {
		contains, words := service.CheckSensitiveText(meta.CombineText)
		if contains {
			logger.LogWarn(c, fmt.Sprintf("user sensitive words detected: %s", strings.Join(words, ", ")))
			newAPIError = types.NewError(err, types.ErrorCodeSensitiveWordsDetected)
			return
		}
	}

	tokens, err := service.EstimateRequestToken(c, meta, relayInfo)
	if err != nil {
		newAPIError = types.NewError(err, types.ErrorCodeCountTokenFailed)
		return
	}

	relayInfo.SetEstimatePromptTokens(tokens)

	priceData, err := helper.ModelPriceHelper(c, relayInfo, tokens, meta)
	if err != nil {
		newAPIError = types.NewError(err, types.ErrorCodeModelPriceError, types.ErrOptionWithStatusCode(http.StatusBadRequest))
		return
	}

	// common.SetContextKey(c, constant.ContextKeyTokenCountMeta, meta)

	if priceData.FreeModel {
		logger.LogInfo(c, fmt.Sprintf("模型 %s 免费，跳过预扣费", relayInfo.OriginModelName))
	} else {
		newAPIError = service.PreConsumeBilling(c, priceData.QuotaToPreConsume, relayInfo)
		if newAPIError != nil {
			return
		}
	}

	defer func() {
		// Only return quota if downstream failed and quota was actually pre-consumed
		if newAPIError != nil {
			newAPIError = service.NormalizeViolationFeeError(newAPIError)
			if relayInfo.Billing != nil {
				relayInfo.Billing.Refund(c)
			}
			service.ChargeViolationFeeIfNeeded(c, relayInfo, newAPIError)
		}
	}()

	retryParam := &service.RetryParam{
		Ctx:         c,
		TokenGroup:  relayInfo.TokenGroup,
		ModelName:   relayInfo.OriginModelName,
		RequestPath: c.Request.URL.Path,
		Retry:       common.GetPointer(0),
	}
	relayInfo.RetryIndex = 0
	relayInfo.LastError = nil

	var lastChannelId int
	var lastKeyIndex int
	var lastChannelName string
	var triedKeyIndices map[int]bool
	// boundChannel is a channel a model-chain failover already selected for
	// the next attempt. It must bypass the key/channel switch below: that path
	// re-selects through the distributor, which excludes every channel in
	// "use_channel" and so could not serve the same channel again.
	var boundChannel *model.Channel

	gwPlan := gateway.GetGatewayPlanFromContext(c)
	effectiveMaxRetries := common.RetryTimes
	if gwPlan != nil {
		if gwMax := gateway.GetMaxRetries(gwPlan); gwMax > 0 {
			effectiveMaxRetries = gwMax
		}
	}
	// A model chain may need one attempt per listed model even when the
	// per-model retry budget is 0 (the default): chain failover is the list's
	// contract, not a retry of the same model.
	if gwMax := gateway.ModelsForChainRetries(gwPlan); gwMax > effectiveMaxRetries {
		effectiveMaxRetries = gwMax
	}

	// Suppress per-attempt error logs and failed consume logs during the retry
	// loop. Instead, collect retry history in the context and create ONE
	// consolidated log entry after the loop exits (success or failure).
	setRetryLogSuppression(c, true)

	// Quota-exhaustion failover is deterministic: skip the switch delay for
	// the provider picked right after a quota-exhausted failure.
	skipSwitchDelay := false

	for ; retryParam.GetRetry() <= effectiveMaxRetries; retryParam.IncreaseRetry() {
		relayInfo.RetryIndex = retryParam.GetRetry()

		var channel *model.Channel
		var channelErr *types.NewAPIError

		if boundChannel != nil {
			// A chain failover already bound the target channel for this
			// attempt; re-selecting here would lose it (the distributor
			// excludes every channel in "use_channel").
			channel = boundChannel
			boundChannel = nil
			triedKeyIndices = make(map[int]bool)
		} else if lastChannelId > 0 && newAPIError != nil {
			if gateway.ShouldRetryByKey(gwPlan) {
				sameChannel, cacheErr := model.CacheGetChannel(lastChannelId)

				if cacheErr == nil && sameChannel != nil {
					allTried := triedKeyIndices != nil && len(triedKeyIndices) >= len(sameChannel.GetKeys())

					if !allTried && sameChannel.HasMoreEnabledKeys(lastKeyIndex) {
						newIdx, advanced := sameChannel.AdvanceToNextKey(lastKeyIndex)
						if advanced {
							logger.LogInfo(c, fmt.Sprintf("retry %d/%d: channel #%d (%s) key switch: index %d -> %d, reason: status %d",
								retryParam.GetRetry(), effectiveMaxRetries, lastChannelId, lastChannelName, lastKeyIndex, newIdx, newAPIError.StatusCode))
							setupErr := middleware.SetupContextForSelectedChannel(c, sameChannel, relayInfo.OriginModelName)
							if setupErr != nil {
								channel, channelErr = getChannel(c, relayInfo, retryParam)
								triedKeyIndices = make(map[int]bool)
							} else {
								channel = sameChannel
							}
						}
					}
				}
			}
			if channel == nil && channelErr == nil {
				logger.LogInfo(c, fmt.Sprintf("retry %d/%d: channel #%d (%s) all keys exhausted, trying different channel",
					retryParam.GetRetry(), effectiveMaxRetries, lastChannelId, lastChannelName))
				if delay := gateway.GetProviderSwitchDelay(gwPlan); delay > 0 && !skipSwitchDelay {
					logger.LogInfo(c, fmt.Sprintf("retry %d/%d: provider switch delay %v", retryParam.GetRetry(), effectiveMaxRetries, delay))
					time.Sleep(delay)
				}
				channel, channelErr = getChannel(c, relayInfo, retryParam)
				triedKeyIndices = make(map[int]bool)
			}
		} else {
			channel, channelErr = getChannel(c, relayInfo, retryParam)
			triedKeyIndices = make(map[int]bool)
		}

		if channelErr != nil {
			// The current model has no usable channel left (every channel
			// tried, all keys exhausted or providers cooling down). A chain
			// request is not done yet: move on to the next untried listed
			// model, which is the chain's failover contract.
			if gateway.IsModelChainRequest(gwPlan) {
				if target, ok := gateway.AdvanceModelChain(c, gwPlan, &gateway.ChainRetryParam{ModelName: retryParam.ModelName}, lastChannelId); ok {
					logger.LogInfo(c, fmt.Sprintf("retry %d/%d: model failover: model %s -> %s (channel #%d %s) [previous model unavailable: %s]",
						retryParam.GetRetry(), effectiveMaxRetries, relayInfo.OriginModelName, target.Candidate.ActualModel, target.Channel.Id, target.Channel.Name, channelErr.Error()))
					// Price and request DTO were built for the previous model;
					// if they cannot be rebuilt the next attempt fails with the
					// rebuild error and the chain keeps advancing.
					newAPIError = bindChainTarget(c, relayInfo, retryParam, relayFormat, target)
					boundChannel = target.Channel
					continue
				}
			}
			logger.LogError(c, channelErr.Error())
			newAPIError = channelErr
			break
		}

		lastChannelId = channel.Id
		lastChannelName = channel.Name
		lastKeyIndex = common.GetContextKeyInt(c, constant.ContextKeyChannelMultiKeyIndex)
		triedKeyIndices[lastKeyIndex] = true

		addUsedChannel(c, channel.Id)
		bodyStorage, bodyErr := common.GetBodyStorage(c)
		if bodyErr != nil {
			// Ensure consistent 413 for oversized bodies even when error occurs later (e.g., retry path)
			if common.IsRequestBodyTooLargeError(bodyErr) || errors.Is(bodyErr, common.ErrRequestBodyTooLarge) {
				newAPIError = types.NewErrorWithStatusCode(bodyErr, types.ErrorCodeReadRequestBodyFailed, http.StatusRequestEntityTooLarge, types.ErrOptionWithSkipRetry())
			} else {
				newAPIError = types.NewErrorWithStatusCode(bodyErr, types.ErrorCodeReadRequestBodyFailed, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
			}
			break
		}
		c.Request.Body = io.NopCloser(bodyStorage)

		switch relayFormat {
		case types.RelayFormatOpenAIRealtime:
			newAPIError = relay.WssHelper(c, relayInfo)
		case types.RelayFormatClaude:
			newAPIError = relay.ClaudeHelper(c, relayInfo)
		case types.RelayFormatGemini:
			newAPIError = geminiRelayHandler(c, relayInfo)
		default:
			newAPIError = relayHandler(c, relayInfo)
		}

		if newAPIError == nil {
			relayInfo.LastError = nil
			service.RecordChannelSuccess(channel.Id)
			return
		}

		newAPIError = service.NormalizeViolationFeeError(newAPIError)
		relayInfo.LastError = newAPIError

		processChannelError(c, *types.NewChannelError(channel.Id, channel.Type, channel.Name, channel.ChannelInfo.IsMultiKey, common.GetContextKeyString(c, constant.ContextKeyChannelKey), channel.GetAutoBan()), newAPIError)

		appendRetryAttempt(c, relayInfo, channel, newAPIError)

		quotaExhausted := gateway.IsQuotaExhaustedError(newAPIError.StatusCode, newAPIError.Error())
		skipSwitchDelay = quotaExhausted

		// Tier requests and ordered-dispatch requests (auto/auto-free/
		// auto-<capability> capability lists, model alias lists,
		// model_name_mapping chains) fail over along the plan's candidate
		// chain: the plan is the admin-ordered model pool, so the next untried
		// chain candidate is the intended failover target. Chain failover runs
		// before shouldRetry because moving to the next listed model is the
		// point of an ordered list — it must not be gated by the per-model
		// retry budget or the failed status code. Provider cooldown is not
		// consulted: the failed provider is on cooldown by now, and the chain
		// order is the admin's failover contract, not a health ranking.
		// Every other request skips this entirely — zero change to the existing
		// retry path.
		if gateway.IsModelChainRequest(gwPlan) {
			if next, ok := gateway.NextChainCandidate(c, gwPlan, channel.Id); ok {
				nextCh, chErr := model.CacheGetChannel(next.ChannelId)
				if chErr == nil && nextCh != nil && nextCh.Status == common.ChannelStatusEnabled {
					target := &gateway.ChainTarget{Candidate: next, Channel: nextCh, OwnChannel: true}
					gateway.RecordUsedModel(c, next)
					gateway.RewriteRequestBodyModel(c, next.ActualModel)
					logger.LogInfo(c, fmt.Sprintf("retry %d/%d: model failover: model %s -> %s (channel #%d %s)",
						retryParam.GetRetry(), effectiveMaxRetries, relayInfo.OriginModelName, next.ActualModel, nextCh.Id, nextCh.Name))
					// Price and request DTO were built for the head model; the next
					// model may have its own price and defaults (e.g. max_tokens).
					// On failure keep the next model and let the chain continue:
					// its attempt fails with the reload error as LastError.
					newAPIError = bindChainTarget(c, relayInfo, retryParam, relayFormat, target)
					// The next iteration consumes boundChannel directly, so it
					// never falls into the failed attempt's key/channel switch.
					boundChannel = nextCh
					continue
				}
			}
		}

		if !shouldRetry(c, newAPIError, effectiveMaxRetries-retryParam.GetRetry()) {
			break
		}
		// Quota exhaustion is deterministic — fail over to the next channel
		// immediately instead of waiting out the backoff.
		if backoff := gateway.GetBackoffInterval(gwPlan, retryParam.GetRetry()); backoff > 0 && !quotaExhausted {
			logger.LogInfo(c, fmt.Sprintf("retry %d/%d: backoff %v before next attempt", retryParam.GetRetry(), effectiveMaxRetries, backoff))
			time.Sleep(backoff)
		}
	}

	useChannel := c.GetStringSlice("use_channel")
	if len(useChannel) > 1 {
		retryLogStr := fmt.Sprintf("重试：%s", strings.Trim(strings.Join(strings.Fields(fmt.Sprint(useChannel)), "->"), "[]"))
		logger.LogInfo(c, retryLogStr)
	}
	if newAPIError != nil {
		recordConsolidatedFailedLog(c, relayInfo)
		gopool.Go(func() {
			perfmetrics.RecordRelaySample(relayInfo, false, 0)
		})
	}
}

var upgrader = websocket.Upgrader{
	Subprotocols: []string{"realtime"}, // WS 握手支持的协议，如果有使用 Sec-WebSocket-Protocol，则必须在此声明对应的 Protocol TODO add other protocol
	CheckOrigin: func(r *http.Request) bool {
		return true // 允许跨域
	},
}

func addUsedChannel(c *gin.Context, channelId int) {
	useChannel := c.GetStringSlice("use_channel")
	useChannel = append(useChannel, fmt.Sprintf("%d", channelId))
	c.Set("use_channel", useChannel)
}

func fastTokenCountMetaForPricing(request dto.Request) *types.TokenCountMeta {
	if request == nil {
		return &types.TokenCountMeta{}
	}
	meta := &types.TokenCountMeta{
		TokenType: types.TokenTypeTokenizer,
	}
	switch r := request.(type) {
	case *dto.GeneralOpenAIRequest:
		maxCompletionTokens := lo.FromPtrOr(r.MaxCompletionTokens, uint(0))
		maxTokens := lo.FromPtrOr(r.MaxTokens, uint(0))
		if maxCompletionTokens > maxTokens {
			meta.MaxTokens = int(maxCompletionTokens)
		} else {
			meta.MaxTokens = int(maxTokens)
		}
	case *dto.OpenAIResponsesRequest:
		meta.MaxTokens = int(lo.FromPtrOr(r.MaxOutputTokens, uint(0)))
	case *dto.ClaudeRequest:
		meta.MaxTokens = int(lo.FromPtr(r.MaxTokens))
	case *dto.ImageRequest:
		// Pricing for image requests depends on ImagePriceRatio; safe to compute even when CountToken is disabled.
		return r.GetTokenCountMeta()
	default:
		// Best-effort: leave CombineText empty to avoid large allocations.
	}
	return meta
}

// reloadForFailoverModel rebuilds the request DTO and the price data for the
// model a chain failover just switched to. The request body model has already
// been rewritten, so the rebuilt DTO carries the next model's defaults (e.g.
// max_tokens) and the price matches the model actually serving the request.
func reloadForFailoverModel(c *gin.Context, info *relaycommon.RelayInfo, relayFormat types.RelayFormat) *types.NewAPIError {
	request, err := helper.GetAndValidateRequest(c, relayFormat)
	if err != nil {
		return types.NewError(err, types.ErrorCodeInvalidRequest)
	}
	info.Request = request
	meta := request.GetTokenCountMeta()
	priceData, err := helper.ModelPriceHelper(c, info, info.GetEstimatePromptTokens(), meta)
	if err != nil {
		return types.NewError(err, types.ErrorCodeModelPriceError, types.ErrOptionWithStatusCode(http.StatusBadRequest))
	}
	info.PriceData = priceData
	return nil
}

// channelMetaFromContext rebuilds the relay's channel binding from the channel
// context SetupContextForSelectedChannel just wrote, for the channels whose
// identity the relay info itself carries (relayInfo.ChannelMeta).
func channelMetaFromContext(c *gin.Context, ch *model.Channel) *relaycommon.ChannelMeta {
	return &relaycommon.ChannelMeta{
		ChannelId:            ch.Id,
		ChannelType:          ch.Type,
		ChannelCreateTime:    ch.CreatedTime,
		ChannelBaseUrl:       ch.GetBaseURL(),
		ApiKey:               common.GetContextKeyString(c, constant.ContextKeyChannelKey),
		ChannelSetting:       ch.GetSetting(),
		ParamOverride:        common.GetContextKeyStringMap(c, constant.ContextKeyChannelParamOverride),
		HeadersOverride:      common.GetContextKeyStringMap(c, constant.ContextKeyChannelHeaderOverride),
		ChannelMultiKeyIndex: common.GetContextKeyInt(c, constant.ContextKeyChannelMultiKeyIndex),
		ChannelIsMultiKey:    common.GetContextKeyBool(c, constant.ContextKeyChannelIsMultiKey),
	}
}

// bindChainTarget points the retry loop's next attempt at a chain failover
// target: the retry picker's model, the channel binding (so the next attempt
// keeps exactly this channel instead of redispatching through the native
// channel selection), and the request DTO plus price rebuilt for the model
// that will actually serve it. It returns the reload error, which becomes the
// attempt's LastError: the target stays bound either way so the chain keeps
// advancing past a model whose request cannot be rebuilt.
func bindChainTarget(c *gin.Context, info *relaycommon.RelayInfo, retryParam *service.RetryParam, relayFormat types.RelayFormat, target *gateway.ChainTarget) *types.NewAPIError {
	nextCh, nextModel := target.Channel, target.Candidate.ActualModel
	retryParam.ModelName = nextModel
	common.SetContextKey(c, constant.ContextKeyAutoGroupIndex, 0)
	common.SetContextKey(c, constant.ContextKeyAutoGroupRetryIndex, 0)

	if newAPIError := middleware.SetupContextForSelectedChannel(c, nextCh, nextModel); newAPIError != nil {
		return newAPIError
	}
	info.ChannelMeta = channelMetaFromContext(c, nextCh)
	common.SetContextKey(c, constant.ContextKeyGatewayLockedChannelId, nextCh.Id)
	info.OriginModelName = nextModel
	common.SetContextKey(c, constant.ContextKeyGatewayActualModel, nextModel)
	return reloadForFailoverModel(c, info, relayFormat)
}

func getChannel(c *gin.Context, info *relaycommon.RelayInfo, retryParam *service.RetryParam) (*model.Channel, *types.NewAPIError) {
	if info.ChannelMeta == nil {
		autoBan := c.GetBool("auto_ban")
		autoBanInt := 1
		if !autoBan {
			autoBanInt = 0
		}
		return &model.Channel{
			Id:      c.GetInt("channel_id"),
			Type:    c.GetInt("channel_type"),
			Name:    c.GetString("channel_name"),
			AutoBan: &autoBanInt,
		}, nil
	}
	channel, selectGroup, err := service.CacheGetRandomSatisfiedChannel(retryParam)

	info.PriceData.GroupRatioInfo = helper.HandleGroupRatio(c, info)

	if err != nil {
		return nil, types.NewError(fmt.Errorf("获取分组 %s 下模型 %s 的可用渠道失败（retry）: %s", selectGroup, info.OriginModelName, err.Error()), types.ErrorCodeGetChannelFailed, types.ErrOptionWithSkipRetry())
	}
	if channel == nil {
		return nil, types.NewError(fmt.Errorf("分组 %s 下模型 %s 的可用渠道不存在（retry）", selectGroup, info.OriginModelName), types.ErrorCodeGetChannelFailed, types.ErrOptionWithSkipRetry())
	}

	newAPIError := middleware.SetupContextForSelectedChannel(c, channel, info.OriginModelName)
	if newAPIError != nil {
		return nil, newAPIError
	}
	return channel, nil
}

func shouldRetry(c *gin.Context, openaiErr *types.NewAPIError, retryTimes int) bool {
	if openaiErr == nil {
		return false
	}
	if service.ShouldSkipRetryAfterChannelAffinityFailure(c) {
		return false
	}
	if types.IsChannelError(openaiErr) {
		return true
	}
	if types.IsSkipRetryError(openaiErr) {
		return false
	}
	if retryTimes <= 0 {
		return false
	}
	if _, ok := c.Get("specific_channel_id"); ok {
		// Gateway-locked channels should allow retry to switch providers.
		// Token-prefix specified channels (sk-channel_xxx) should not retry.
		if _, gwOk := common.GetContextKey(c, constant.ContextKeyGatewayLockedChannelId); !gwOk {
			return false
		}
	}
	code := openaiErr.StatusCode
	if code >= 200 && code < 300 {
		return false
	}
	// Quota exhaustion (e.g. DevEco 403 "used up your free quota") is
	// permanent for this provider until the cycle resets. The provider is
	// force-cooled in processChannelError; retrying here means failing over
	// to another channel (tried/cooldown channels are excluded from
	// selection). The loop fails only when no channel is left.
	if gateway.IsQuotaExhaustedError(openaiErr.StatusCode, openaiErr.Error()) {
		return true
	}
	if code < 100 || code > 599 {
		return true
	}
	// Gateway retry config takes precedence when a plan exists.
	if plan := gateway.GetGatewayPlanFromContext(c); plan != nil {
		if retryable, decided := gateway.ShouldRetryWithGatewayConfig(plan, code); decided {
			return retryable
		}
	}
	if operation_setting.IsAlwaysSkipRetryCode(openaiErr.GetErrorCode()) {
		return false
	}
	return operation_setting.ShouldRetryByStatusCode(code)
}

func processChannelError(c *gin.Context, channelError types.ChannelError, err *types.NewAPIError) {
	logger.LogError(c, fmt.Sprintf("channel error (channel #%d, status code: %d): %s", channelError.ChannelId, err.StatusCode, common.LocalLogPreview(err.Error())))
	service.RecordChannelFailure(channelError.ChannelId, err.StatusCode)
	gateway.RecordProviderFailureForChannel(c, channelError.ChannelId)
	// Quota exhaustion is unrecoverable for this provider until the quota
	// cycle resets — cool it down immediately (both provider-level for the
	// gateway plan and channel-level for native channel selection) instead
	// of waiting for the failure threshold.
	if gateway.IsQuotaExhaustedError(err.StatusCode, err.Error()) {
		gateway.ForceProviderCooldownForChannel(c, channelError.ChannelId)
		service.ForceChannelCooldown(channelError.ChannelId)
	}
	// 不要使用context获取渠道信息，异步处理时可能会出现渠道信息不一致的情况
	// do not use context to get channel info, there may be inconsistent channel info when processing asynchronously
	if service.ShouldDisableChannel(err) && channelError.AutoBan {
		gopool.Go(func() {
			service.DisableChannel(channelError, err.ErrorWithStatusCode())
		})
	}

	if constant.ErrorLogEnabled && types.IsRecordErrorLog(err) && !isRetryLogSuppressed(c) {
		// 保存错误日志到mysql中
		userId := c.GetInt("id")
		tokenName := c.GetString("token_name")
		modelName := c.GetString("original_model")
		tokenId := c.GetInt("token_id")
		userGroup := c.GetString("group")
		channelId := c.GetInt("channel_id")
		other := make(map[string]interface{})
		if c.Request != nil && c.Request.URL != nil {
			other["request_path"] = c.Request.URL.Path
		}
		other["error_type"] = err.GetErrorType()
		other["error_code"] = err.GetErrorCode()
		other["status_code"] = err.StatusCode
		other["channel_id"] = channelId
		other["channel_name"] = c.GetString("channel_name")
		other["channel_type"] = c.GetInt("channel_type")
		adminInfo := make(map[string]interface{})
		adminInfo["use_channel"] = c.GetStringSlice("use_channel")
		isMultiKey := common.GetContextKeyBool(c, constant.ContextKeyChannelIsMultiKey)
		if isMultiKey {
			adminInfo["is_multi_key"] = true
			adminInfo["multi_key_index"] = common.GetContextKeyInt(c, constant.ContextKeyChannelMultiKeyIndex)
		}
		service.AppendChannelAffinityAdminInfo(c, adminInfo)
		other["admin_info"] = adminInfo
		startTime := common.GetContextKeyTime(c, constant.ContextKeyRequestStartTime)
		if startTime.IsZero() {
			startTime = time.Now()
		}
		useTimeSeconds := int(time.Since(startTime).Seconds())
		model.RecordErrorLog(c, userId, channelId, modelName, tokenName, err.MaskSensitiveErrorWithStatusCode(), tokenId, useTimeSeconds, common.GetContextKeyBool(c, constant.ContextKeyIsStream), userGroup, other)
	}

}

func RelayMidjourney(c *gin.Context) {
	relayInfo, err := relaycommon.GenRelayInfo(c, types.RelayFormatMjProxy, nil, nil)

	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"description": fmt.Sprintf("failed to generate relay info: %s", err.Error()),
			"type":        "upstream_error",
			"code":        4,
		})
		return
	}

	var mjErr *dto.MidjourneyResponse
	switch relayInfo.RelayMode {
	case relayconstant.RelayModeMidjourneyNotify:
		mjErr = relay.RelayMidjourneyNotify(c)
	case relayconstant.RelayModeMidjourneyTaskFetch, relayconstant.RelayModeMidjourneyTaskFetchByCondition:
		mjErr = relay.RelayMidjourneyTask(c, relayInfo.RelayMode)
	case relayconstant.RelayModeMidjourneyTaskImageSeed:
		mjErr = relay.RelayMidjourneyTaskImageSeed(c)
	case relayconstant.RelayModeSwapFace:
		mjErr = relay.RelaySwapFace(c, relayInfo)
	default:
		mjErr = relay.RelayMidjourneySubmit(c, relayInfo)
	}
	//err = relayMidjourneySubmit(c, relayMode)
	log.Println(mjErr)
	if mjErr != nil {
		statusCode := http.StatusBadRequest
		if mjErr.Code == 30 {
			mjErr.Result = "当前分组负载已饱和，请稍后再试，或升级账户以提升服务质量。"
			statusCode = http.StatusTooManyRequests
		}
		c.JSON(statusCode, gin.H{
			"description": fmt.Sprintf("%s %s", mjErr.Description, mjErr.Result),
			"type":        "upstream_error",
			"code":        mjErr.Code,
		})
		channelId := c.GetInt("channel_id")
		logger.LogError(c, fmt.Sprintf("relay error (channel #%d, status code %d): %s", channelId, statusCode, fmt.Sprintf("%s %s", mjErr.Description, mjErr.Result)))
	}
}

func RelayNotImplemented(c *gin.Context) {
	err := types.OpenAIError{
		Message: "API not implemented",
		Type:    "new_api_error",
		Param:   "",
		Code:    "api_not_implemented",
	}
	c.JSON(http.StatusNotImplemented, gin.H{
		"error": err,
	})
}

func RelayNotFound(c *gin.Context) {
	err := types.OpenAIError{
		Message: fmt.Sprintf("Invalid URL (%s %s)", c.Request.Method, c.Request.URL.Path),
		Type:    "invalid_request_error",
		Param:   "",
		Code:    "",
	}
	c.JSON(http.StatusNotFound, gin.H{
		"error": err,
	})
}

func RelayTaskFetch(c *gin.Context) {
	relayInfo, err := relaycommon.GenRelayInfo(c, types.RelayFormatTask, nil, nil)
	if err != nil {
		c.JSON(http.StatusInternalServerError, &dto.TaskError{
			Code:       "gen_relay_info_failed",
			Message:    err.Error(),
			StatusCode: http.StatusInternalServerError,
		})
		return
	}
	if taskErr := relay.RelayTaskFetch(c, relayInfo.RelayMode); taskErr != nil {
		respondTaskError(c, taskErr)
	}
}

func RelayTask(c *gin.Context) {
	relayInfo, err := relaycommon.GenRelayInfo(c, types.RelayFormatTask, nil, nil)
	if err != nil {
		c.JSON(http.StatusInternalServerError, &dto.TaskError{
			Code:       "gen_relay_info_failed",
			Message:    err.Error(),
			StatusCode: http.StatusInternalServerError,
		})
		return
	}

	if taskErr := relay.ResolveOriginTask(c, relayInfo); taskErr != nil {
		respondTaskError(c, taskErr)
		return
	}

	var result *relay.TaskSubmitResult
	var taskErr *dto.TaskError
	defer func() {
		if taskErr != nil && relayInfo.Billing != nil {
			relayInfo.Billing.Refund(c)
		}
	}()

	retryParam := &service.RetryParam{
		Ctx:         c,
		TokenGroup:  relayInfo.TokenGroup,
		ModelName:   relayInfo.OriginModelName,
		RequestPath: c.Request.URL.Path,
		Retry:       common.GetPointer(0),
	}

	for ; retryParam.GetRetry() <= common.RetryTimes; retryParam.IncreaseRetry() {
		var channel *model.Channel

		if lockedCh, ok := relayInfo.LockedChannel.(*model.Channel); ok && lockedCh != nil {
			channel = lockedCh
			if retryParam.GetRetry() > 0 {
				if setupErr := middleware.SetupContextForSelectedChannel(c, channel, relayInfo.OriginModelName); setupErr != nil {
					taskErr = service.TaskErrorWrapperLocal(setupErr.Err, "setup_locked_channel_failed", http.StatusInternalServerError)
					break
				}
			}
		} else {
			var channelErr *types.NewAPIError
			channel, channelErr = getChannel(c, relayInfo, retryParam)
			if channelErr != nil {
				logger.LogError(c, channelErr.Error())
				taskErr = service.TaskErrorWrapperLocal(channelErr.Err, "get_channel_failed", http.StatusInternalServerError)
				break
			}
		}

		addUsedChannel(c, channel.Id)
		bodyStorage, bodyErr := common.GetBodyStorage(c)
		if bodyErr != nil {
			if common.IsRequestBodyTooLargeError(bodyErr) || errors.Is(bodyErr, common.ErrRequestBodyTooLarge) {
				taskErr = service.TaskErrorWrapperLocal(bodyErr, "read_request_body_failed", http.StatusRequestEntityTooLarge)
			} else {
				taskErr = service.TaskErrorWrapperLocal(bodyErr, "read_request_body_failed", http.StatusBadRequest)
			}
			break
		}
		c.Request.Body = io.NopCloser(bodyStorage)

		result, taskErr = relay.RelayTaskSubmit(c, relayInfo)
		if taskErr == nil {
			service.RecordChannelSuccess(channel.Id)
			break
		}

		if !taskErr.LocalError {
			processChannelError(c,
				*types.NewChannelError(channel.Id, channel.Type, channel.Name, channel.ChannelInfo.IsMultiKey,
					common.GetContextKeyString(c, constant.ContextKeyChannelKey), channel.GetAutoBan()),
				types.NewOpenAIError(taskErr.Error, types.ErrorCodeBadResponseStatusCode, taskErr.StatusCode))
		}

		if !shouldRetryTaskRelay(c, channel.Id, taskErr, common.RetryTimes-retryParam.GetRetry()) {
			break
		}
	}

	useChannel := c.GetStringSlice("use_channel")
	if len(useChannel) > 1 {
		retryLogStr := fmt.Sprintf("重试：%s", strings.Trim(strings.Join(strings.Fields(fmt.Sprint(useChannel)), "->"), "[]"))
		logger.LogInfo(c, retryLogStr)
	}

	// ── 成功：结算 + 日志 + 插入任务 ──
	if taskErr == nil {
		if settleErr := service.SettleBilling(c, relayInfo, result.Quota); settleErr != nil {
			common.SysError("settle task billing error: " + settleErr.Error())
		}
		service.LogTaskConsumption(c, relayInfo)

		task := model.InitTask(result.Platform, relayInfo)
		task.PrivateData.UpstreamTaskID = result.UpstreamTaskID
		task.PrivateData.BillingSource = relayInfo.BillingSource
		task.PrivateData.SubscriptionId = relayInfo.SubscriptionId
		task.PrivateData.TokenId = relayInfo.TokenId
		task.PrivateData.NodeName = common.NodeName
		task.PrivateData.BillingContext = &model.TaskBillingContext{
			ModelPrice:      relayInfo.PriceData.ModelPrice,
			GroupRatio:      relayInfo.PriceData.GroupRatioInfo.GroupRatio,
			ModelRatio:      relayInfo.PriceData.ModelRatio,
			OtherRatios:     relayInfo.PriceData.OtherRatios(),
			OriginModelName: relayInfo.OriginModelName,
			PerCallBilling:  common.StringsContains(constant.TaskPricePatches, relayInfo.OriginModelName) || relayInfo.PriceData.UsePrice,
		}
		task.Quota = result.Quota
		task.Data = result.TaskData
		task.Action = relayInfo.Action
		if insertErr := task.Insert(); insertErr != nil {
			common.SysError("insert task error: " + insertErr.Error())
		}
	}

	if taskErr != nil {
		respondTaskError(c, taskErr)
	}
}

// respondTaskError 统一输出 Task 错误响应（含 429 限流提示改写）
func respondTaskError(c *gin.Context, taskErr *dto.TaskError) {
	if taskErr.StatusCode == http.StatusTooManyRequests {
		taskErr.Message = "当前分组上游负载已饱和，请稍后再试"
	}
	c.JSON(taskErr.StatusCode, taskErr)
}

func shouldRetryTaskRelay(c *gin.Context, channelId int, taskErr *dto.TaskError, retryTimes int) bool {
	if taskErr == nil {
		return false
	}
	if service.ShouldSkipRetryAfterChannelAffinityFailure(c) {
		return false
	}
	if retryTimes <= 0 {
		return false
	}
	if _, ok := c.Get("specific_channel_id"); ok {
		// Gateway-locked channels should allow retry to switch providers.
		// Token-prefix specified channels (sk-channel_xxx) should not retry.
		if _, gwOk := common.GetContextKey(c, constant.ContextKeyGatewayLockedChannelId); !gwOk {
			return false
		}
	}
	if taskErr.StatusCode == http.StatusTooManyRequests {
		return true
	}
	if taskErr.StatusCode == 307 {
		return true
	}
	if taskErr.StatusCode/100 == 5 {
		// 超时不重试
		if operation_setting.IsAlwaysSkipRetryStatusCode(taskErr.StatusCode) {
			return false
		}
		return true
	}
	if taskErr.StatusCode == http.StatusBadRequest {
		return false
	}
	if taskErr.StatusCode == 408 {
		// azure处理超时不重试
		return false
	}
	if taskErr.LocalError {
		return false
	}
	if taskErr.StatusCode/100 == 2 {
		return false
	}
	return true
}

func recordFailedConsumeLog(c *gin.Context, relayInfo *relaycommon.RelayInfo, channel *model.Channel, apiErr *types.NewAPIError) {
	if relayInfo == nil || channel == nil || apiErr == nil {
		return
	}
	if !common.LogConsumeEnabled {
		return
	}

	startTime := common.GetContextKeyTime(c, constant.ContextKeyRequestStartTime)
	useTimeSeconds := 0
	if !startTime.IsZero() {
		useTimeSeconds = int(time.Since(startTime).Seconds())
	}

	tokenName := c.GetString("token_name")
	group := relayInfo.UsingGroup
	if group == "" {
		group = c.GetString("group")
	}

	other := map[string]interface{}{
		"error_type":   apiErr.GetErrorType(),
		"error_code":   apiErr.GetErrorCode(),
		"status_code":  apiErr.StatusCode,
		"error_reason": apiErr.MaskSensitiveErrorWithStatusCode(),
	}

	if gw, ok := c.Get("_gateway_plan"); ok {
		if plan, ok := gw.(*gateway.GatewayPlan); ok && plan != nil {
			other["gateway_group"] = common.GetContextKeyString(c, constant.ContextKeyUsingGroup)
			if len(plan.Candidates) > 0 {
				other["gateway_provider"] = plan.Candidates[0].ProviderId
				other["gateway_actual_model"] = plan.Candidates[0].ActualModel
			}
			other["gateway_affinity_status"] = "disabled"
			if plan.Profile != nil && plan.Profile.Affinity != nil && plan.Profile.Affinity.Enabled {
				if plan.AffinityHit {
					other["gateway_affinity_status"] = "hit"
				} else {
					other["gateway_affinity_status"] = "miss"
				}
			}
		}
	}

	model.RecordConsumeLog(c, relayInfo.UserId, model.RecordConsumeLogParams{
		ChannelId:        channel.Id,
		PromptTokens:     0,
		CompletionTokens: 0,
		ModelName:        relayInfo.OriginModelName,
		TokenName:        tokenName,
		Quota:            0,
		Content:          "请求失败: " + apiErr.MaskSensitiveErrorWithStatusCode(),
		TokenId:          relayInfo.TokenId,
		UseTimeSeconds:   useTimeSeconds,
		IsStream:         relayInfo.IsStream,
		Group:            group,
		Other:            other,
	})
}
