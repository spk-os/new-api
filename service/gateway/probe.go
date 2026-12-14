package gateway

import (
	"context"
	"fmt"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/bytedance/gopkg/util/gopool"
)

// ChannelProbeFunc is injected by main.go (controller.ProbeChannelForGateway)
// because gateway cannot import controller/service. nil is treated as a
// failed probe (conservative cooldown).
var ChannelProbeFunc func(ctx context.Context, channelId int, model string) error

// probeSem bounds the number of probes running concurrently across the
// process. A probe that cannot acquire a slot fails immediately so the
// provider cools down instead of waiting.
var probeSem = make(chan struct{}, 4)

// launchProviderProbe runs an asynchronous health probe for a provider parked
// in the pending state by RecordProviderFailureProbeGate. It never blocks the
// caller. The result is accepted only when the captured epoch still matches
// the provider's health entry. On success the channel is healthy, so the
// failing session is negatively bound to avoid this provider+model pair for
// the configured TTL; on failure/timeout the channel itself is unhealthy and
// only enters the real cooldown (no session binding is created).
func launchProviderProbe(providerId string, epoch uint64, channelId int, actualModel, sessionId string) {
	gopool.Go(func() {
		start := nowFunc()
		common.SysLog(fmt.Sprintf("gateway: provider probe start provider=%s channel=%d model=%s", providerId, channelId, actualModel))

		select {
		case probeSem <- struct{}{}:
			defer func() { <-probeSem }()
		default:
			common.SysError(fmt.Sprintf("gateway: provider probe rejected (concurrency limit) provider=%s channel=%d model=%s", providerId, channelId, actualModel))
			ResolveProbeFailure(providerId, epoch)
			return
		}

		_, timeoutSec, avoidTTLSec := probeDefaults()
		probeTimeout := time.Duration(timeoutSec) * time.Second

		ctx, cancel := context.WithTimeout(context.Background(), probeTimeout+2*time.Second)
		defer cancel()

		resultCh := make(chan error, 1)
		go func() {
			defer func() {
				if r := recover(); r != nil {
					resultCh <- fmt.Errorf("probe panic: %v", r)
				}
			}()
			if ChannelProbeFunc == nil {
				resultCh <- fmt.Errorf("channel probe hook not configured")
				return
			}
			resultCh <- ChannelProbeFunc(ctx, channelId, actualModel)
		}()

		elapsed := func() time.Duration { return nowFunc().Sub(start) }
		select {
		case err := <-resultCh:
			if err == nil {
				if ResolveProbeSuccess(providerId, epoch) {
					if sessionId != "" {
						SetSessionAvoid(sessionId, providerId, actualModel, time.Duration(avoidTTLSec)*time.Second)
					}
					common.SysLog(fmt.Sprintf("gateway: provider probe success provider=%s channel=%d model=%s elapsed=%v", providerId, channelId, actualModel, elapsed()))
				} else {
					common.SysLog(fmt.Sprintf("gateway: provider probe discarded provider=%s channel=%d model=%s elapsed=%v result=success", providerId, channelId, actualModel, elapsed()))
				}
				return
			}
			if ResolveProbeFailure(providerId, epoch) {
				common.SysError(fmt.Sprintf("gateway: provider probe failure provider=%s channel=%d model=%s elapsed=%v err=%v", providerId, channelId, actualModel, elapsed(), err))
			} else {
				common.SysLog(fmt.Sprintf("gateway: provider probe discarded provider=%s channel=%d model=%s elapsed=%v result=failure", providerId, channelId, actualModel, elapsed()))
			}
		case <-time.After(probeTimeout):
			if ResolveProbeFailure(providerId, epoch) {
				common.SysError(fmt.Sprintf("gateway: provider probe timeout provider=%s channel=%d model=%s elapsed=%v", providerId, channelId, actualModel, elapsed()))
			} else {
				common.SysLog(fmt.Sprintf("gateway: provider probe discarded provider=%s channel=%d model=%s elapsed=%v result=timeout", providerId, channelId, actualModel, elapsed()))
			}
		}
	})
}
