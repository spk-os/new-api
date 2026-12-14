package controller

import (
	"context"
	"errors"
	"fmt"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
)

// ProbeChannelForGateway is the gateway provider probe hook
// (gateway.ChannelProbeFunc). It checks that the channel can serve one chat
// completion in streaming mode with no billing impact: testChannel's
// settleTestQuota is pure computation (zero deduction) and a successful probe
// writes one consume log with TokenName "Model test". For deveco the adaptor
// falls back to chatID when Session-Id is absent, and in-stream 200 errors are
// turned into 502 by the DoResponse peek, so the probe classifies them as
// failures. Channel-level success is recorded here because gateway cannot
// import service.
func ProbeChannelForGateway(ctx context.Context, channelId int, modelName string) error {
	uid, err := resolveChannelTestUserID(nil)
	if err != nil {
		return err
	}
	ch, err := model.CacheGetChannel(channelId)
	if err != nil {
		return err
	}
	if ch == nil || ch.Status != common.ChannelStatusEnabled {
		return fmt.Errorf("channel #%d is not enabled", channelId)
	}
	result := testChannel(ctx, ch, uid, modelName, string(constant.EndpointTypeOpenAI), true)
	if result.localErr != nil {
		return result.localErr
	}
	if result.newAPIError != nil {
		return errors.New(result.newAPIError.Error())
	}
	service.RecordChannelSuccess(channelId)
	return nil
}
