package router

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/plugins"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListModelsSupportsOpenAIAndGeminiAuthentication(t *testing.T) {
	setupRelayRouterTestDB(t)

	user := model.User{
		Username: "models-user",
		Status:   common.UserStatusEnabled,
		Group:    "default",
		Quota:    100,
	}
	require.NoError(t, model.DB.Create(&user).Error)
	require.NoError(t, model.DB.Create(&model.Token{
		UserId:         user.Id,
		Key:            "modelstestkey",
		Status:         common.TokenStatusEnabled,
		ExpiredTime:    -1,
		UnlimitedQuota: true,
	}).Error)

	engine := gin.New()
	SetRelayRouter(engine)

	tests := []struct {
		name           string
		path           string
		headerName     string
		expectedObject string
		expectedField  string
	}{
		{
			name:           "OpenAI bearer token",
			path:           "/v1/models",
			headerName:     "Authorization",
			expectedObject: "list",
			expectedField:  "data",
		},
		{
			name:          "Gemini API key header",
			path:          "/v1/models",
			headerName:    "x-goog-api-key",
			expectedField: "models",
		},
		{
			name:          "Gemini API key query",
			path:          "/v1/models?key=modelstestkey",
			expectedField: "models",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, test.path, nil)
			if test.headerName != "" {
				value := "modelstestkey"
				if test.headerName == "Authorization" {
					value = "Bearer " + value
				}
				request.Header.Set(test.headerName, value)
			}

			engine.ServeHTTP(recorder, request)

			require.Equal(t, http.StatusOK, recorder.Code)
			var payload map[string]any
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &payload))
			assert.Contains(t, payload, test.expectedField)
			assert.NotContains(t, payload, "error")
			if test.expectedObject != "" {
				assert.Equal(t, test.expectedObject, payload["object"])
			}
		})
	}
}

func TestGeminiRelayHandsLongRunningPredictionToPluginRoute(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, i18n.Init())
	user := model.User{Username: "veo-user", Status: common.UserStatusEnabled, Group: "default", Quota: 100}
	require.NoError(t, model.DB.Create(&user).Error)
	require.NoError(t, model.DB.Create(&model.Token{UserId: user.Id, Key: "veotestkey", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true}).Error)

	engine := gin.New()
	SetRelayRouter(engine)
	source, err := plugins.Source("google")
	require.NoError(t, err)
	registry := jsplugin.NewRegistry()
	_, err = registry.RegisterFactory(source, jsplugin.Options{Key: "google"})
	require.NoError(t, err)
	// The plugin route authenticates as in production, then names itself.
	handlers := func(generation *jsplugin.RoutingGeneration, group jsplugin.RouteGroup) []gin.HandlerFunc {
		production := productionPluginRouteHandlers(generation, group)
		return []gin.HandlerFunc{production[0], production[1], production[2], func(c *gin.Context) {
			c.String(http.StatusOK, "plugin %s for user %d", group.Bindings[0].Plugin.Meta.Key, c.GetInt("id"))
		}}
	}
	require.NoError(t, registry.SetGenerationPreparer(newPluginGenerationBuilder(engine.Routes(), nil, handlers).prepare))
	require.Empty(t, registry.RoutingErrors())
	previousRegistry := defaultPluginDispatcher.registry
	defaultPluginDispatcher.registry = registry
	t.Cleanup(func() { defaultPluginDispatcher.registry = previousRegistry })
	engine.NoRoute(defaultPluginDispatcher.dispatch)

	for _, testCase := range []struct {
		method   string
		path     string
		toPlugin bool
	}{
		{method: http.MethodPost, path: "/v1beta/models/veo-3.1-generate-preview:predictLongRunning", toPlugin: true},
		{method: http.MethodGet, path: "/v1beta/models/veo-3.1-generate-preview/operations/task_sample", toPlugin: true},
		{method: http.MethodPost, path: "/v1beta/models/gemini-2.5-flash:generateContent"},
	} {
		t.Run(testCase.path, func(t *testing.T) {
			request := httptest.NewRequest(testCase.method, testCase.path, strings.NewReader(`{}`))
			request.Header.Set("x-goog-api-key", "veotestkey")
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, request)

			if testCase.toPlugin {
				assert.Equal(t, fmt.Sprintf("plugin google for user %d", user.Id), recorder.Body.String())
				return
			}
			// The relay looks for a Gemini channel serving the model; there is none.
			assert.Equal(t, http.StatusNotFound, recorder.Code)
			assert.Contains(t, recorder.Body.String(), `"code":"model_not_found"`)
		})
	}
}

func TestVercelDecisionRelay(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, i18n.Init())
	require.NoError(t, model.DB.AutoMigrate(&model.Channel{}, &model.Log{}))
	service.InitHttpClient()
	oldMemoryCache := common.MemoryCacheEnabled
	oldLog := common.LogConsumeEnabled
	common.MemoryCacheEnabled, common.LogConsumeEnabled = false, true
	oldRatios := ratio_setting.ModelRatio2JSONString()
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"decision-local":1}`))
	t.Cleanup(func() {
		common.MemoryCacheEnabled, common.LogConsumeEnabled = oldMemoryCache, oldLog
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(oldRatios))
	})
	user := model.User{Username: "decision-test", Status: common.UserStatusEnabled, Group: "default", Quota: 10000, Setting: `{"billing_preference":"wallet_only"}`}
	require.NoError(t, model.DB.Create(&user).Error)
	require.NoError(t, model.DB.Create(&model.Token{
		UserId: user.Id, Key: "decisionclienttoken", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true,
	}).Error)

	type upstreamRequest struct {
		path, query, auth, googleKey, body string
	}
	requests := make(chan upstreamRequest, 10)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		requests <- upstreamRequest{r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization"), r.Header.Get("X-Goog-Api-Key"), string(body)}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(string(body), "no-usage"):
			_, _ = io.WriteString(w, `{"answers":[{"type":"predicate","name":"refund","probability":0.9}]}`)
		case r.URL.Path == "/typesafe/v1/systemone":
			_, _ = io.WriteString(w, `{"answers":{"refund":{"type":"noul","noul":0.9}},"usage":{"input_tokens":7,"output_tokens":0}}`)
		default:
			_, _ = io.WriteString(w, `{"answers":[{"type":"predicate","name":"refund","probability":0.9}],"usage":{"input_tokens":7,"output_tokens":0}}`)
		}
	}))
	t.Cleanup(upstream.Close)
	baseURL := upstream.URL
	mapping := `{"decision-local":"google/gemini-decision-2"}`
	priority := int64(9)
	// A higher priority non-Vercel channel must never receive these requests.
	other := model.Channel{Type: constant.ChannelTypeOpenAI, Name: "other", Status: common.ChannelStatusEnabled, Key: "other", Models: "decision-local", Group: "default", Priority: &priority, BaseURL: &baseURL}
	vercel := model.Channel{Type: constant.ChannelTypeVercel, Name: "vercel", Status: common.ChannelStatusEnabled, Key: "upstream-test-token", Models: "decision-local", Group: "default", ModelMapping: &mapping, BaseURL: &baseURL}
	for _, ch := range []*model.Channel{&other, &vercel} {
		require.NoError(t, model.DB.Create(ch).Error)
		require.NoError(t, ch.AddAbilities(nil))
	}
	engine := gin.New()
	SetRelayRouter(engine)
	for _, tc := range []struct {
		name, path, aiKey, body, upstreamPath, reply string
		status                                       int
	}{
		{"OpenAI", "/v1/decisions", "bearer", `{"model":"decision-local","input":"Refunded","questions":[{"type":"predicate","name":"refund","instructions":"Refunded?"}]}`, "/v1/decisions", `"probability":0.9`, 200},
		{"Gemini", "/v1beta/decisions?key=must-not-forward", "google", `{"model":"decision-local","input":[{"type":"text","text":"Refunded"}],"questions":{"refund":{"type":"noul","instructions":"Refunded?"}}}`, "/v1/decisions", `"noul":0.9`, 200},
		{"TypeSafe", "/v1/typesafe/systemone", "bearer", `{"model":"decision-local","state":"Refunded","questions":{"refund":{"type":"noul","instructions":"Refunded?"}}}`, "/typesafe/v1/systemone", `"noul":0.9`, 200},
		{"auth required", "/v1beta/decisions", "", `{"model":"decision-local","input":"test","questions":{}}`, "", `"error"`, 401},
		{"fallback cannot change billed model", "/v1/decisions", "bearer", `{"model":"decision-local","input":"test","questions":[{"type":"predicate","instructions":"Refunded?"}],"providerOptions":{"gateway":{"models":["test"]}}}`, "", `"error"`, 400},
		{"missing usage fails closed", "/v1/decisions", "bearer", `{"model":"decision-local","input":"no-usage","questions":[{"type":"predicate","instructions":"Refunded?"}]}`, "/v1/decisions", `"error"`, 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			switch tc.aiKey {
			case "bearer":
				req.Header.Set("Authorization", "Bearer decisionclienttoken")
			case "google":
				req.Header.Set("x-goog-api-key", "decisionclienttoken")
			}
			res := httptest.NewRecorder()
			engine.ServeHTTP(res, req)
			require.Equal(t, tc.status, res.Code, res.Body.String())
			assert.Contains(t, res.Body.String(), tc.reply)
			if tc.upstreamPath != "" {
				select {
				case got := <-requests:
					assert.Equal(t, tc.upstreamPath, got.path)
					assert.Empty(t, got.query)
					assert.Empty(t, got.googleKey)
					assert.Equal(t, "Bearer upstream-test-token", got.auth)
					assert.Contains(t, got.body, `"model":"google/gemini-decision-2"`)
					if tc.name == "Gemini" {
						assert.Contains(t, got.body, `"type":"predicate"`)
						assert.Contains(t, res.Body.String(), `"total_input_tokens":7`)
					}
				default:
					t.Fatal("expected an upstream request")
				}
			}
			assert.Empty(t, requests)
		})
	}
	var logs []model.Log
	require.NoError(t, model.DB.Where("type = ?", model.LogTypeConsume).Find(&logs).Error)
	require.Len(t, logs, 3)
	for _, entry := range logs {
		assert.Equal(t, vercel.Id, entry.ChannelId)
		assert.Equal(t, 7, entry.PromptTokens)
		assert.Equal(t, 0, entry.CompletionTokens)
		assert.Equal(t, 7, entry.Quota)
	}
}

func setupRelayRouterTestDB(t *testing.T) {
	t.Helper()

	gin.SetMode(gin.TestMode)
	originalIsMasterNode := common.IsMasterNode
	originalRedisEnabled := common.RedisEnabled
	originalSQLitePath := common.SQLitePath
	originalMainDatabaseType := common.MainDatabaseType()
	originalLogDatabaseType := common.LogDatabaseType()
	originalSQLDSN, hadSQLDSN := os.LookupEnv("SQL_DSN")

	common.IsMasterNode = false
	common.RedisEnabled = false
	common.SQLitePath = fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	require.NoError(t, os.Setenv("SQL_DSN", "local"))
	require.NoError(t, model.InitDB())
	model.LOG_DB = model.DB
	require.NoError(t, model.DB.AutoMigrate(&model.User{}, &model.Token{}, &model.Ability{}))

	t.Cleanup(func() {
		if sqlDB, err := model.DB.DB(); err == nil {
			_ = sqlDB.Close()
		}
		common.IsMasterNode = originalIsMasterNode
		common.RedisEnabled = originalRedisEnabled
		common.SQLitePath = originalSQLitePath
		common.SetDatabaseTypes(originalMainDatabaseType, originalLogDatabaseType)
		if hadSQLDSN {
			require.NoError(t, os.Setenv("SQL_DSN", originalSQLDSN))
		} else {
			require.NoError(t, os.Unsetenv("SQL_DSN"))
		}
	})
}
