package relay

import (
	"bytes"
	"errors"
	"net/http"

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relay/channel/vercel"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relay/requestplugin"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

// VercelDecisionHelper uses the normal relay and billing session for all three
// wire formats. It only writes the response after validating the usage and,
// for Gemini, converting the answers back to the client's protocol.
func VercelDecisionHelper(c *gin.Context, info *relaycommon.RelayInfo) *types.NewAPIError {
	info.InitChannelMeta(c)
	if info.ChannelType != constant.ChannelTypeVercel {
		return types.NewError(errors.New("decision endpoints require a Vercel channel"), types.ErrorCodeInvalidRequest)
	}
	request, ok := info.Request.(*dto.DecisionRequest)
	if !ok {
		return types.NewError(errors.New("invalid decision request"), types.ErrorCodeInvalidRequest, types.ErrOptionWithSkipRetry())
	}
	if err := helper.ModelMappedHelper(c, info, request); err != nil {
		return types.NewError(err, types.ErrorCodeChannelModelMappedError, types.ErrOptionWithSkipRetry())
	}

	adaptor := &vercel.Adaptor{}
	adaptor.Init(info)
	data, err := vercel.BuildDecisionRequest(c.Request.URL.Path, request.RawBody, info.UpstreamModelName)
	if err != nil {
		return types.NewErrorWithStatusCode(err, types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}
	data, apiErr := requestplugin.Outbound(c, info, data)
	if apiErr != nil {
		return apiErr
	}
	if len(info.ParamOverride) > 0 {
		data, err = relaycommon.ApplyParamOverrideWithRelayInfo(data, info)
		if err != nil {
			return newAPIErrorFromParamOverride(err)
		}
	}
	if err := vercel.ValidateDecisionTarget(data, info.UpstreamModelName); err != nil {
		return types.NewErrorWithStatusCode(err, types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}
	if apiErr := requestplugin.Egress(c, info, data); apiErr != nil {
		return apiErr
	}

	response, err := adaptor.DoRequest(c, info, bytes.NewReader(data))
	if err != nil {
		return types.NewOpenAIError(err, types.ErrorCodeDoRequestFailed, http.StatusBadGateway)
	}
	resp, ok := response.(*http.Response)
	if !ok || resp == nil {
		return types.NewOpenAIError(errors.New("missing decision response"), types.ErrorCodeBadResponse, http.StatusBadGateway)
	}
	usage, apiErr := vercel.ReadDecisionResponse(c, info, resp, data)
	if apiErr != nil {
		return apiErr
	}
	service.PostTextConsumeQuota(c, info, usage, nil)
	return nil
}
