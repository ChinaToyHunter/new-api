package dto

import (
	"encoding/json"

	"github.com/QuantumNous/new-api/relaykit/types"
)

// DecisionRequest preserves the provider-specific request shape until the
// relay knows the selected channel and its model mapping.
type DecisionRequest struct {
	BaseRequest
	Model     string          `json:"model"`
	Questions json.RawMessage `json:"questions"`
	RawBody   json.RawMessage `json:"-"`
}

func (r *DecisionRequest) GetTokenCountMeta() *types.TokenCountMeta {
	return &types.TokenCountMeta{TokenType: types.TokenTypeTokenizer, CombineText: string(r.RawBody)}
}

func (r *DecisionRequest) SetModelName(model string) {
	r.Model = model
}
