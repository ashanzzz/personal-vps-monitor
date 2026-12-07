package api

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ashanzzz/personal-vps-monitor/pkg/core/audit"
	"github.com/ashanzzz/personal-vps-monitor/pkg/core/config"
	"github.com/ashanzzz/personal-vps-monitor/pkg/core/scheduler"
	"github.com/ashanzzz/personal-vps-monitor/pkg/core/store"
	"github.com/ashanzzz/personal-vps-monitor/pkg/mcp"
	"github.com/ashanzzz/personal-vps-monitor/pkg/providers"
	"github.com/ashanzzz/personal-vps-monitor/pkg/providers/lazycat"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

func timeoutExcept(d time.Duration, skipPrefixes ...string) func(http.Handler) http.Handler {
	timeoutMW := middleware.Timeout(d)
	return func(next http.Handler) http.Handler {
		wrapped := timeoutMW(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for _, prefix := range skipPrefixes {
				if strings.HasPrefix(r.URL.Path, prefix) {
					next.ServeHTTP(w, r)
					return
				}
			}
			wrapped.ServeHTTP(w, r)
		})
	}
}

func NewRouter() http.Handler {
	// 初始化后台智能巡检调度器
	scheduler.Init()

	r := chi.NewRouter()

	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	r.Use(SecurityMiddleware)
	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)
	r.Use(timeoutExcept(45*time.Second, "/sse", "/message", "/api/lazycat/terminal/ws", "/api/lazycat/terminal/exec", "/api/lazycat/sync", "/api/lazycat/ports/republish", "/api/lazycat/singbox/deploy", "/api/lazycat/singbox/health", "/api/instances/"))

	r.Get("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "healthy",
			"time":   time.Now().Format(time.RFC3339),
		})
	})

	r.Get("/version", func(w http.ResponseWriter, r *http.Request) {
		respondJSON(w, http.StatusOK, map[string]interface{}{
			"service": "personal-vps-monitor",
			"version": "v2.0.0-modular",
			"arch":    "go-static-headless",
		})
	})

	// 自动挂载 AI 原生 MCP SSE 协议端点 (/sse, /message) 并强制身份鉴权拦截
	if srv, err := mcp.New(); err == nil {
		srv.AttachSSE(r, RequireAuthMiddleware)
	} else {
		log.Printf("[Router] Warning: failed to mount MCP SSE endpoints: %v", err)
	}

	r.Route("/api", func(r chi.Router) {
		r.Get("/version", func(w http.ResponseWriter, r *http.Request) {
			respondJSON(w, http.StatusOK, map[string]interface{}{
				"service": "personal-vps-monitor",
				"version": "v2.0.0-modular",
				"arch":    "go-static-headless",
			})
		})

		r.Get("/health", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"status": "healthy",
				"time":   time.Now().Format(time.RFC3339),
			})
		})

		// 管理员认证公开接口 (/api/auth/status, /api/auth/login, /api/auth/setup, /api/auth/logout)
		registerAuthRoutes(r)

		// 业务接口全量身份拦截保护 (无论是局域网还是公网，未认证一律 401 拦截)
		r.Group(func(r chi.Router) {
			r.Use(RequireAuthMiddleware)

			// 密码修改接口
			r.Post("/auth/change-password", handleChangePassword)

			// 网关控制端点
			registerGatewayRoutes(r)

			// 基础系统与告警兼容端点
			r.Get("/system/unraid-status", func(w http.ResponseWriter, r *http.Request) {
				report := config.ProbeUnraidContainers(r.Context())
				respondJSON(w, http.StatusOK, report)
			})
			r.Get("/events", func(w http.ResponseWriter, r *http.Request) {
				respondJSON(w, http.StatusOK, []interface{}{})
			})
			r.Get("/settings", func(w http.ResponseWriter, r *http.Request) {
				respondJSON(w, http.StatusOK, map[string]interface{}{
					"refresh_interval":   60,
					"auto_refresh_token": true,
					"request_timeout":    10,
					"request_retries":    3,
				})
			})
			// 智能巡检调度器状态与极速突发控制
			r.Get("/scheduler/status", handleGetSchedulerStatus)
			r.Get("/refresh/status", handleGetSchedulerStatus) // 兼容旧接口
			r.Post("/scheduler/burst", handleTriggerBurst)

			// 购买计划与智能狙击规则 (Purchase Plans)
			r.Get("/plans", handleListPlans)
			r.Post("/plans", handleCreatePlan)
			r.Put("/plans/{id}", handleUpdatePlan)
			r.Delete("/plans/{id}", handleDeletePlan)
			r.Post("/plans/{id}/toggle", handleTogglePlan)
			r.Post("/plans/buy-item", handleBuyMarketItemDirect)

			// 市场宏观数据与历史走势
			r.Get("/market/stats", handleGetMarketStats)

			// 查询已激活驱动列表
			r.Get("/providers", handleListProviders)

			// 聚合查询全网实例
			r.Get("/instances", handleUnifiedInstances)

			// 聚合查询二手集市转让商品
			r.Get("/market", handleUnifiedMarket)

			// 官方新机在线商店
			r.Get("/store", handleUnifiedStore)

			// 全局模块刷新时间戳
			r.Get("/system/refresh-times", handleGetRefreshTimes)

			// 批量触发每日签到 / 指定厂商单点签到
			r.Post("/checkin", handleUnifiedCheckin)
			r.Post("/checkin/{provider}", handleSingleCheckin)

			// 行为审计日志接口 (查询过去 30 天)
			r.Get("/audit", handleGetAudit)
			r.Post("/audit/prune", handlePruneAudit)

			// 厂商 API 凭证与 Token 配置热加载
			r.Get("/settings/tokens", handleGetTokens)
			r.Post("/settings/tokens", handleSaveTokens)

			// 厂商快捷登录与免密鉴权接口 (支持 2FA 动态码与免密自动续期)
			r.Post("/akile/login", handleAkileLogin)
			r.Post("/akile/refresh-token", handleAkileRefreshToken)
			r.Post("/lazycat/login", handleLazyCatLogin)
			r.Post("/acck/login", handleAcckLogin)

			// 极速鉴权健康摘要、一键免密登录、单服务独立同步与凭据管理
			r.Get("/vendor/health-summary", handleVendorHealthSummary)
			r.Post("/vendor/quick-login/{provider}", handleVendorQuickLogin)
			r.Post("/vendor/sync/{provider}", handleVendorSingleSync)
			r.Post("/vendor/credentials/save", handleSaveProviderCredentials)
			r.Post("/vendor/vault/sync", handleVaultSync)
			r.Post("/vendor/vault/ciphers", handleVaultListCiphers)
			r.Post("/vendor/vault/bind", handleVaultBindCipher)
			r.Post("/vendor/test-and-save", handleVendorTestAndSave)

			// 懒猫云特化端点 (WebSocket 终端不施加 30s 短请求超时；exec/sync 支持自定义长超时)
			r.Route("/lazycat", func(r chi.Router) {
				r.Get("/terminal/ws", handleLazyCatTerminalWS)
				r.With(middleware.Timeout(120*time.Second)).Post("/terminal/exec", handleLazyCatTerminalExec)
				r.With(middleware.Timeout(180*time.Second)).Post("/sync", handleLazyCatSync)
				r.With(middleware.Timeout(90*time.Second)).Post("/ports/republish", handleLazyCatPortRepublish)
				r.With(middleware.Timeout(240*time.Second)).Post("/singbox/deploy", handleLazyCatSingBoxDeploy)
				r.With(middleware.Timeout(60*time.Second)).Get("/singbox/health", handleLazyCatSingBoxHealth)
				r.Group(func(r chi.Router) {
					r.Use(middleware.Timeout(30 * time.Second))
					r.Get("/instances", handleLazyCatInstances)
					r.Get("/ports", handleLazyCatPorts)
					r.Post("/ports", handleLazyCatAddPort)
					r.Delete("/ports/{id}", handleLazyCatDeletePort)
					r.Get("/detail", handleLazyCatInstanceDetail)
					r.Get("/fleet-probe", handleLazyCatFleetProbe)
					r.Get("/container/egress-nodes", handleLazyCatEgressNodes)
					r.Get("/egress-subscriptions", handleLazyCatEgressSubscriptions)
					r.Post("/checkin", handleLazyCatCheckin)
				})
			})

			// 普通独立主机代理生命周期管理与 SSH 执行引擎 (REST API & 链式代理导出)
			registerInstanceExecRoutes(r)
		})
	})

	// 挂载 React SPA 前端静态服务 (自动 fallback 至 index.html)
	mountFrontend(r)

	return r
}

func handleListProviders(w http.ResponseWriter, r *http.Request) {
	all := providers.GetAll()
	type item struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	res := make([]item, 0, len(all))
	for _, p := range all {
		res = append(res, item{ID: p.ID(), Name: p.Name()})
	}
	respondJSON(w, http.StatusOK, res)
}

func handleUnifiedInstances(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	targetProvider := r.URL.Query().Get("provider")
	forceRefresh := r.URL.Query().Get("refresh") == "true" || r.URL.Query().Get("force") == "true"

	cache, err := store.SyncAllInstancesDaily(ctx, forceRefresh)
	if err != nil && cache == nil {
		respondJSON(w, http.StatusInternalServerError, map[string]string{"error": "获取每日资产缓存失败: " + err.Error()})
		return
	}

	// 列表接口一律脱敏：明文 SSH / Root 密码绝不下发到任何浏览器端，
	// 内部 SSH 拨号仍直接使用持久化缓存中的原始凭据，互不影响。
	// 详情抽屉按需通过独立鉴权接口单独取用。
	filtered := make([]providers.Instance, 0, len(cache.Instances))
	for _, inst := range cache.Instances {
		if targetProvider != "" && targetProvider != "all" && !strings.EqualFold(inst.ProviderID, targetProvider) {
			continue
		}
		filtered = append(filtered, inst)
	}
	filtered = redactInstanceSecrets(filtered)

	providerErrors := make(map[string]string)
	for id, st := range cache.ProviderStatus {
		if st.Status == "error" {
			providerErrors[id] = st.Message
		}
	}

	respondJSON(w, http.StatusOK, map[string]interface{}{
		"total":                  len(filtered),
		"instances":              filtered,
		"provider_status":        cache.ProviderStatus,
		"provider_errors":        providerErrors,
		"last_synced_at":         cache.LastSyncedAt,
		"next_scheduled_sync":    cache.NextScheduledSync,
		"refreshed_at":           time.Now().Format("2006-01-02 15:04:05"),
		"provider_refresh_times": store.GetAllRefreshTimes(),
	})
}

func isAuthError(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "401") || strings.Contains(s, "token") || strings.Contains(s, "unauthorized") || strings.Contains(s, "token无效")
}

type marketFetchResult struct {
	items []providers.MarketItem
	err   error
}

// 集市聚合短期结果缓存：避免首屏并发与轮询反复触发上游慢速抓取
type marketCacheEntry struct {
	items       []providers.MarketItem
	errors      map[string]string
	refreshedAt time.Time
}

var (
	marketCacheMu  sync.Mutex
	marketCache    = make(map[string]*marketCacheEntry)
	marketCacheTTL = 45 * time.Second
)

// 官方商城聚合短期结果缓存：与集市共用 TTL 语义，
// 避免每次首屏都串行打三家上游（实测最坏 24s）。
type storeCacheEntry struct {
	products    []providers.StoreProduct
	refreshedAt time.Time
}

var (
	storeCacheMu sync.Mutex
	storeCache   = make(map[string]*storeCacheEntry)
)

func marketResponsePayload(items []providers.MarketItem, errs map[string]string, refreshedAt time.Time, cached bool) map[string]interface{} {
	if errs == nil {
		errs = map[string]string{}
	}
	if items == nil {
		items = make([]providers.MarketItem, 0)
	}
	return map[string]interface{}{
		"total":                  len(items),
		"items":                  items,
		"provider_errors":        errs,
		"refreshed_at":           refreshedAt.Format(time.RFC3339),
		"provider_refresh_times": store.GetAllRefreshTimes(),
		"cached":                 cached,
	}
}

func handleUnifiedMarket(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	targetProvider := r.URL.Query().Get("provider")
	if targetProvider == "all" {
		targetProvider = ""
	}
	force := r.URL.Query().Get("force") == "true" || r.URL.Query().Get("refresh") == "true"
	cacheKey := targetProvider
	if cacheKey == "" {
		cacheKey = "all"
	}

	// 命中短期缓存直接返回，彻底消除首屏阻塞与重复上游抓取
	if !force {
		marketCacheMu.Lock()
		if entry := marketCache[cacheKey]; entry != nil && time.Since(entry.refreshedAt) < marketCacheTTL {
			items, errs, refreshedAt := entry.items, entry.errors, entry.refreshedAt
			marketCacheMu.Unlock()
			respondJSON(w, http.StatusOK, marketResponsePayload(items, errs, refreshedAt, true))
			return
		}
		marketCacheMu.Unlock()
	}

	// 并发抓取各厂商集市，单家慢速或超时不再拖垮整站响应
	type providerJob struct {
		id string
		ml providers.MarketLister
	}
	jobs := make([]providerJob, 0, 4)
	for _, p := range providers.GetAll() {
		if targetProvider != "" && !strings.EqualFold(p.ID(), targetProvider) {
			continue
		}
		if ml, ok := p.(providers.MarketLister); ok {
			jobs = append(jobs, providerJob{id: p.ID(), ml: ml})
		}
	}

	results := make([]providers.MarketItem, 0, 128)
	rawItems := make([]store.UpsertItemInput, 0, 128)
	providerErrors := make(map[string]string)
	syncedProviders := make([]string, 0, len(jobs))

	if len(jobs) > 0 {
		fetched := make([]marketFetchResult, len(jobs))
		var wg sync.WaitGroup
		for i, job := range jobs {
			wg.Add(1)
			go func(idx int, job providerJob) {
				defer wg.Done()
				pCtx, pCancel := context.WithTimeout(ctx, 6*time.Second)
				items, err := job.ml.ListMarketItems(pCtx)
				pCancel()
				fetched[idx] = marketFetchResult{items: items, err: err}
			}(i, job)
		}
		wg.Wait()

		for i, job := range jobs {
			res := fetched[i]
			if res.err != nil {
				// 鉴权失效：后台异步自愈，本请求立即回落持久化缓存，绝不阻塞首屏
				if isAuthError(res.err) {
					log.Printf("[Market] provider %s encountered auth error: %v, scheduling background recover", job.id, res.err)
					go func(id string) {
						rCtx, rCancel := context.WithTimeout(context.Background(), 45*time.Second)
						defer rCancel()
						_ = store.TryAutoRecoverProvider(rCtx, id)
					}(job.id)
				}
				log.Printf("[Market] provider %s failed to list live market: %v (falling back to cached store)", job.id, res.err)
				providerErrors[job.id] = res.err.Error()
				for _, rec := range store.GetActiveMarketRecords(job.id) {
					diff, tag := store.CalculateBargainIndex(rec.Name, rec.Price)
					results = append(results, providers.MarketItem{
						ProviderID:      rec.Provider,
						ID:              rec.ID,
						Name:            rec.Name,
						Price:           rec.Price,
						RenewalPrice:    rec.RenewalPrice,
						DiscountPercent: rec.DiscountPercent,
						ResetPrice:      rec.ResetPrice,
						PlatformFee:     rec.PlatformFee,
						FlowUsed:        rec.FlowUsed,
						Cycle:           rec.Cycle,
						CycleName:       rec.CycleName,
						MonthlyPrice:    rec.MonthlyPrice,
						Location:        rec.Location,
						Bandwidth:       rec.Bandwidth,
						ConfigDesc:      rec.ConfigDesc,
						CPU:             rec.CPU,
						Memory:          rec.Memory,
						Disk:            rec.Disk,
						TrafficTotal:    rec.TrafficTotal,
						Detail:          rec.Detail,
						IPCheckDetail:   rec.IPCheckDetail,
						DueTime:         rec.DueTime,
						SLA:             rec.SLA,
						CanBuy:          rec.CanBuy,
						PortLimit:       rec.PortLimit,
						SellerUsername:  rec.SellerUsername,
						SellerUserID:    rec.SellerUserID,
						MarketType:      rec.MarketType,
						CreatedAt:       rec.LastSeenAt,
						DiffPercent:     diff,
						BargainTag:      tag,
					})
				}
				continue
			}

			syncedProviders = append(syncedProviders, job.id)
			store.RecordRefreshTime("market:" + job.id)
			for _, it := range res.items {
				diff, tag := store.CalculateBargainIndex(it.Name, it.Price)
				it.DiffPercent = diff
				it.BargainTag = tag
				results = append(results, it)
				rawItems = append(rawItems, store.UpsertItemInput{
					ID:              it.ID,
					Provider:        it.ProviderID,
					Name:            it.Name,
					Price:           it.Price,
					RenewalPrice:    it.RenewalPrice,
					DiscountPercent: it.DiscountPercent,
					ResetPrice:      it.ResetPrice,
					PlatformFee:     it.PlatformFee,
					FlowUsed:        it.FlowUsed,
					Cycle:           it.Cycle,
					CycleName:       it.CycleName,
					MonthlyPrice:    it.MonthlyPrice,
					Location:        it.Location,
					Bandwidth:       it.Bandwidth,
					ConfigDesc:      it.ConfigDesc,
					CPU:             it.CPU,
					Memory:          it.Memory,
					Disk:            it.Disk,
					TrafficTotal:    it.TrafficTotal,
					Detail:          it.Detail,
					IPCheckDetail:   it.IPCheckDetail,
					DueTime:         it.DueTime,
					SLA:             it.SLA,
					CanBuy:          it.CanBuy,
					PortLimit:       it.PortLimit,
					SellerUsername:  it.SellerUsername,
					SellerUserID:    it.SellerUserID,
					MarketType:      it.MarketType,
					BargainTag:      it.BargainTag,
					DiffPercent:     it.DiffPercent,
				})
			}
		}
	}

	// 仅对本次确实成功拉取到的厂商执行缺席下架，杜绝跨平台误判
	if len(syncedProviders) > 0 {
		store.UpsertMarketBatch(rawItems, syncedProviders)
	}
	if targetProvider == "" {
		store.RecordRefreshTime("market:all")
	}

	// 稳定排序，避免并发抓取导致列表顺序抖动
	sort.SliceStable(results, func(i, j int) bool {
		if results[i].ProviderID != results[j].ProviderID {
			return results[i].ProviderID < results[j].ProviderID
		}
		if results[i].Name != results[j].Name {
			return results[i].Name < results[j].Name
		}
		return results[i].ID < results[j].ID
	})

	if len(syncedProviders) > 0 {
		marketCacheMu.Lock()
		marketCache[cacheKey] = &marketCacheEntry{
			items:       results,
			errors:      providerErrors,
			refreshedAt: time.Now(),
		}
		marketCacheMu.Unlock()
	}

	respondJSON(w, http.StatusOK, marketResponsePayload(results, providerErrors, time.Now(), false))
}

type StoreProductItem = providers.StoreProduct

func handleUnifiedStore(w http.ResponseWriter, r *http.Request) {
	provider := r.URL.Query().Get("provider")
	if provider == "all" {
		provider = ""
	}
	force := r.URL.Query().Get("force") == "true" || r.URL.Query().Get("refresh") == "true"
	cacheKey := provider
	if cacheKey == "" {
		cacheKey = "all"
	}

	if !force {
		storeCacheMu.Lock()
		if entry := storeCache[cacheKey]; entry != nil && time.Since(entry.refreshedAt) < marketCacheTTL {
			products, refreshedAt := entry.products, entry.refreshedAt
			storeCacheMu.Unlock()
			respondJSON(w, http.StatusOK, storeResponsePayload(products, refreshedAt, true))
			return
		}
		storeCacheMu.Unlock()
	}

	type storeJob struct {
		id string
		sl providers.StoreLister
	}
	jobs := make([]storeJob, 0, 4)
	for _, p := range providers.GetAll() {
		if provider != "" && !strings.EqualFold(p.ID(), provider) {
			continue
		}
		if sl, ok := p.(providers.StoreLister); ok {
			jobs = append(jobs, storeJob{id: p.ID(), sl: sl})
		}
	}

	// 并发抓取：三家商城同时进行，单家慢速不再叠加成整站延迟
	fetched := make([][]providers.StoreProduct, len(jobs))
	errs := make([]error, len(jobs))
	var wg sync.WaitGroup
	for i, job := range jobs {
		wg.Add(1)
		go func(idx int, job storeJob) {
			defer wg.Done()
			pCtx, pCancel := context.WithTimeout(r.Context(), 8*time.Second)
			items, err := job.sl.ListStoreProducts(pCtx)
			pCancel()

			if err != nil && isAuthError(err) {
				log.Printf("[Store] provider %s encountered auth error: %v, triggering auto-relogin...", job.id, err)
				if store.TryAutoRecoverProvider(r.Context(), job.id) {
					pCtx2, pCancel2 := context.WithTimeout(r.Context(), 8*time.Second)
					items, err = job.sl.ListStoreProducts(pCtx2)
					pCancel2()
				}
			}
			fetched[idx] = items
			errs[idx] = err
		}(i, job)
	}
	wg.Wait()

	products := make([]providers.StoreProduct, 0, 256)
	for i, job := range jobs {
		if errs[i] != nil {
			log.Printf("[Store] provider %s failed to list store products: %v", job.id, errs[i])
			continue
		}
		store.RecordRefreshTime("store:" + job.id)
		products = append(products, fetched[i]...)
	}
	if provider == "" {
		store.RecordRefreshTime("store:all")
	}

	now := time.Now()
	storeCacheMu.Lock()
	storeCache[cacheKey] = &storeCacheEntry{products: products, refreshedAt: now}
	storeCacheMu.Unlock()

	respondJSON(w, http.StatusOK, storeResponsePayload(products, now, false))
}

func storeResponsePayload(products []providers.StoreProduct, refreshedAt time.Time, cached bool) map[string]interface{} {
	if products == nil {
		products = make([]providers.StoreProduct, 0)
	}
	return map[string]interface{}{
		"total":                  len(products),
		"products":               products,
		"refreshed_at":           refreshedAt.Format(time.RFC3339),
		"provider_refresh_times": store.GetAllRefreshTimes(),
		"cached":                 cached,
	}
}

func handleGetRefreshTimes(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, http.StatusOK, store.GetAllRefreshTimes())
}

func handleUnifiedCheckin(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 35*time.Second)
	defer cancel()

	all := providers.GetAll()
	results := make(map[string]*providers.CheckinResult)

	for id, p := range all {
		if ac, ok := p.(providers.AutoCheckin); ok {
			start := time.Now()
			res, err := ac.DoCheckin(ctx)
			if err != nil && isAuthError(err) {
				log.Printf("[Checkin] provider %s encountered auth error: %v, triggering auto-relogin...", id, err)
				if store.TryAutoRecoverProvider(ctx, id) {
					res, err = ac.DoCheckin(ctx)
				}
			}
			dur := time.Since(start).Milliseconds()
			if err != nil {
				results[id] = &providers.CheckinResult{
					Success: false,
					Message: err.Error(),
				}
				scheduler.GetCheckinManager().RecordResult(id, nil, err)
				audit.Record("rest_api", "checkin", id, nil, "FAILED", err.Error(), dur)
			} else {
				results[id] = res
				scheduler.GetCheckinManager().RecordResult(id, res, nil)
				audit.Record("rest_api", "checkin", id, map[string]interface{}{"account": res.Account, "reward": res.Reward, "website": res.Website}, "SUCCESS", res.Message, dur)
			}
		}
	}

	respondJSON(w, http.StatusOK, results)
}

func handleSingleCheckin(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "provider")
	p, ok := providers.Get(id)
	if !ok {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "provider not found: " + id})
		return
	}
	ac, ok := p.(providers.AutoCheckin)
	if !ok {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "provider does not support checkin"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 35*time.Second)
	defer cancel()

	start := time.Now()
	res, err := ac.DoCheckin(ctx)
	if err != nil && isAuthError(err) {
		log.Printf("[Checkin] single provider %s encountered auth error: %v, triggering auto-relogin...", id, err)
		if store.TryAutoRecoverProvider(ctx, id) {
			res, err = ac.DoCheckin(ctx)
		}
	}
	dur := time.Since(start).Milliseconds()
	if err != nil {
		scheduler.GetCheckinManager().RecordResult(id, nil, err)
		audit.Record("rest_api", "checkin", id, nil, "FAILED", err.Error(), dur)
		respondJSON(w, http.StatusOK, &providers.CheckinResult{
			Success: false,
			Message: err.Error(),
		})
		return
	}
	scheduler.GetCheckinManager().RecordResult(id, res, nil)
	audit.Record("rest_api", "checkin", id, map[string]interface{}{"account": res.Account, "reward": res.Reward, "website": res.Website}, "SUCCESS", res.Message, dur)
	respondJSON(w, http.StatusOK, res)
}

func handleGetAudit(w http.ResponseWriter, r *http.Request) {
	days := 7
	if dStr := r.URL.Query().Get("days"); dStr != "" {
		if d, err := strconv.Atoi(dStr); err == nil && d > 0 {
			days = d
		}
	}
	limit := 50
	if lStr := r.URL.Query().Get("limit"); lStr != "" {
		if l, err := strconv.Atoi(lStr); err == nil && l > 0 {
			limit = l
		}
	}
	source := r.URL.Query().Get("source")
	provider := r.URL.Query().Get("provider")
	status := r.URL.Query().Get("status")

	entries, err := audit.Query(audit.QueryOptions{
		Days:     days,
		Limit:    limit,
		Source:   source,
		Provider: provider,
		Status:   status,
	})
	if err != nil {
		respondJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{
		"total":   len(entries),
		"entries": entries,
	})
}

func handlePruneAudit(w http.ResponseWriter, r *http.Request) {
	deleted, err := audit.PruneLogs()
	if err != nil {
		respondJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{
		"status":  "success",
		"deleted": deleted,
	})
}

func handleLazyCatInstances(w http.ResponseWriter, r *http.Request) {
	p, ok := providers.Get("lazycat")
	if !ok {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "lazycat provider not found"})
		return
	}
	im, ok := p.(providers.InstanceManager)
	if !ok {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "provider does not support instance listing"})
		return
	}
	insts, err := im.ListInstances(r.Context())
	if err != nil {
		respondJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	// 统一脱敏：列表接口绝不回传明文 SSH / Root 密码
	respondJSON(w, http.StatusOK, map[string]interface{}{
		"total":     len(insts),
		"instances": redactInstanceSecrets(insts),
	})
}

func handleLazyCatSync(w http.ResponseWriter, r *http.Request) {
	p, ok := providers.Get("lazycat")
	if !ok {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "lazycat provider not found"})
		return
	}
	instID := strings.TrimSpace(r.URL.Query().Get("instance_id"))
	if instID == "" && r.Body != nil {
		var body struct {
			InstanceID string `json:"instance_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err == nil {
			instID = strings.TrimSpace(body.InstanceID)
		}
	}

	start := time.Now()
	var syncErr error
	if lz, isLZ := p.(*lazycat.LazyCatProvider); isLZ {
		syncErr = lz.SyncEgressForInstance(r.Context(), instID)
	} else if es, isES := p.(providers.EgressSyncer); isES {
		syncErr = es.SyncEgress(r.Context())
	} else {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "provider does not support egress syncing"})
		return
	}

	if syncErr != nil {
		dur := time.Since(start).Milliseconds()
		audit.Record("rest_api", "lazycat.egress_sync", "lazycat", map[string]interface{}{"instance_id": instID}, "FAILED", syncErr.Error(), dur)
		respondJSON(w, http.StatusInternalServerError, map[string]string{"error": syncErr.Error()})
		return
	}
	dur := time.Since(start).Milliseconds()
	audit.Record("rest_api", "lazycat.egress_sync", "lazycat", map[string]interface{}{"instance_id": instID}, "SUCCESS", "家宽出口轮询与sing-box热重载完成", dur)
	respondJSON(w, http.StatusOK, map[string]string{"status": "success", "message": "家宽出口轮询与sing-box热重载完成"})
}

func handleLazyCatCheckin(w http.ResponseWriter, r *http.Request) {
	p, ok := providers.Get("lazycat")
	if !ok {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "lazycat provider not found"})
		return
	}
	ac, ok := p.(providers.AutoCheckin)
	if !ok {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "provider does not support checkin"})
		return
	}
	start := time.Now()
	res, err := ac.DoCheckin(r.Context())
	dur := time.Since(start).Milliseconds()
	if err != nil {
		audit.Record("rest_api", "lazycat.checkin", "lazycat", nil, "FAILED", err.Error(), dur)
		respondJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	audit.Record("rest_api", "lazycat.checkin", "lazycat", map[string]interface{}{"account": res.Account, "reward": res.Reward, "website": res.Website}, "SUCCESS", res.Message, dur)
	respondJSON(w, http.StatusOK, res)
}

func maskToken(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if len(s) <= 6 {
		return "******"
	}
	return s[:3] + "******" + s[len(s)-3:]
}

func handleGetTokens(w http.ResponseWriter, r *http.Request) {
	st := config.LoadSavedTokens()
	creds := config.LoadSavedCredentials()

	akile := st.AkileToken
	if akile == "" {
		akile = config.GetProviderToken("akile")
	}
	acck := st.ACCKToken
	if acck == "" {
		acck = config.GetProviderToken("acck")
	}
	lazycat := st.LazyCatToken
	if lazycat == "" {
		lazycat = config.GetProviderToken("lazycat")
	}
	proxy := st.ProxyURL
	if proxy == "" {
		proxy = config.Global.ProxyURL
	}
	lzProxy := st.LazyCatProxyURL
	if lzProxy == "" {
		lzProxy = config.Global.LazyCatProxyURL
	}
	lzEffectiveProxy := lzProxy
	if lzEffectiveProxy == "" {
		lzEffectiveProxy = proxy
	}

	// 解析 Akile Token 状态与到期时间
	_, akileExp, akileHasExp := ParseJWTExp(akile)
	akileExpired := akileHasExp && time.Now().After(akileExp)
	akileSecLeft := int64(0)
	akileExpStr := ""
	if akileHasExp {
		akileExpStr = akileExp.Format("2006-01-02 15:04:05")
		if !akileExpired {
			akileSecLeft = int64(time.Until(akileExp).Seconds())
		}
	}

	// 解析 ACCK Token 状态与到期时间
	_, acckExp, acckHasExp := ParseJWTExp(acck)
	acckExpired := acckHasExp && time.Now().After(acckExp)
	acckSecLeft := int64(0)
	acckExpStr := ""
	if acckHasExp {
		acckExpStr = acckExp.Format("2006-01-02 15:04:05")
		if !acckExpired {
			acckSecLeft = int64(time.Until(acckExp).Seconds())
		}
	}

	// 解析 LazyCat Token 状态与到期时间
	_, lzExp, lzHasExp := ParseJWTExp(lazycat)
	lzExpired := lzHasExp && time.Now().After(lzExp)
	lzSecLeft := int64(0)
	lzExpStr := ""
	if lzHasExp {
		lzExpStr = lzExp.Format("2006-01-02 15:04:05")
		if !lzExpired {
			lzSecLeft = int64(time.Until(lzExp).Seconds())
		}
	}

	respondJSON(w, http.StatusOK, map[string]interface{}{
		"akile_configured":      akile != "",
		"akile_token_masked":    maskToken(akile),
		"akile_expires_at":      akileExpStr,
		"akile_is_expired":      akileExpired,
		"akile_seconds_left":    akileSecLeft,
		"akile_has_credentials": creds.Akile != nil && creds.Akile.Username != "",
		"akile_auto_refresh":    creds.Akile != nil && creds.Akile.AutoRefresh,

		"acck_configured":      acck != "",
		"acck_token_masked":    maskToken(acck),
		"acck_expires_at":      acckExpStr,
		"acck_is_expired":      acckExpired,
		"acck_seconds_left":    acckSecLeft,
		"acck_has_credentials": creds.ACCK != nil && creds.ACCK.Username != "",
		"acck_auto_refresh":    creds.ACCK != nil && creds.ACCK.AutoRefresh,

		"lazycat_configured":      lazycat != "",
		"lazycat_token_masked":    maskToken(lazycat),
		"lazycat_expires_at":      lzExpStr,
		"lazycat_is_expired":      lzExpired,
		"lazycat_seconds_left":    lzSecLeft,
		"lazycat_has_credentials": creds.LazyCat != nil && creds.LazyCat.Username != "",
		"lazycat_auto_refresh":    creds.LazyCat != nil && creds.LazyCat.AutoRefresh,

		"proxy_url":                   proxy,
		"lazycat_proxy_url":           lzProxy,
		"lazycat_effective_proxy_url": lzEffectiveProxy,
	})
}

type SaveTokensRequest struct {
	AkileToken      string  `json:"akile_token"`
	ACCKToken       string  `json:"acck_token"`
	LazyCatToken    string  `json:"lazycat_token"`
	ProxyURL        string  `json:"proxy_url"`
	LazyCatProxyURL *string `json:"lazycat_proxy_url"`
}

func handleSaveTokens(w http.ResponseWriter, r *http.Request) {
	var req SaveTokensRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "无效的 JSON 请求体"})
		return
	}

	start := time.Now()
	var proxyPtr *string
	if strings.TrimSpace(req.ProxyURL) != "" {
		cleaned := strings.TrimSpace(req.ProxyURL)
		proxyPtr = &cleaned
	}
	if err := config.SaveTokensWithProxies(req.AkileToken, req.ACCKToken, req.LazyCatToken, proxyPtr, req.LazyCatProxyURL); err != nil {
		respondJSON(w, http.StatusInternalServerError, map[string]string{"error": "保存 Token 失败: " + err.Error()})
		return
	}

	// 动态重载所有 Provider 驱动
	_ = providers.InitAll(r.Context(), config.Global)

	dur := time.Since(start).Milliseconds()
	audit.Record("rest_api", "settings.update_tokens", "system", map[string]interface{}{
		"akile_updated":   req.AkileToken != "",
		"acck_updated":    req.ACCKToken != "",
		"lazycat_updated": req.LazyCatToken != "",
	}, "SUCCESS", "更新并热加载云厂商 API 凭证", dur)

	respondJSON(w, http.StatusOK, map[string]string{
		"status":  "success",
		"message": "Token 已安全持久化并即时热重载生效",
	})
}

// ==================== 购买计划与智能狙击 Handlers ====================

func handleListPlans(w http.ResponseWriter, r *http.Request) {
	plans := store.ListPlans()
	respondJSON(w, http.StatusOK, map[string]interface{}{
		"total": len(plans),
		"plans": plans,
	})
}

func handleCreatePlan(w http.ResponseWriter, r *http.Request) {
	var req store.PurchasePlan
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "无效的购买计划请求体"})
		return
	}
	created, err := store.CreatePlan(&req)
	if err != nil {
		respondJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	audit.Record("rest_api", "plan.create", "system", map[string]interface{}{
		"plan_id":   created.ID,
		"name":      created.Name,
		"provider":  created.Provider,
		"max_price": created.MaxPrice,
	}, "SUCCESS", "创建 VPS 购买计划: "+created.Name, 0)
	respondJSON(w, http.StatusCreated, created)
}

func handleUpdatePlan(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var rawMap map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&rawMap); err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "无效的请求体"})
		return
	}
	updated, err := store.UpdatePlanMap(id, rawMap)
	if err != nil {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	audit.Record("rest_api", "plan.update", "system", map[string]interface{}{
		"plan_id": updated.ID,
		"name":    updated.Name,
	}, "SUCCESS", "更新购买计划: "+updated.Name, 0)
	respondJSON(w, http.StatusOK, updated)
}

func handleDeletePlan(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if err := store.DeletePlan(id); err != nil {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	audit.Record("rest_api", "plan.delete", "system", map[string]interface{}{"plan_id": id}, "SUCCESS", "删除购买计划", 0)
	respondJSON(w, http.StatusOK, map[string]string{"status": "success", "message": "计划已删除"})
}

func handleTogglePlan(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	plan, err := store.TogglePlan(id)
	if err != nil {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	stateStr := "开启"
	if !plan.IsActive {
		stateStr = "停用"
	}
	audit.Record("rest_api", "plan.toggle", "system", map[string]interface{}{"plan_id": id, "active": plan.IsActive}, "SUCCESS", stateStr+"购买计划: "+plan.Name, 0)
	respondJSON(w, http.StatusOK, plan)
}

func handleBuyMarketItemDirect(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ProviderID string `json:"provider_id"`
		ItemID     string `json:"item_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ProviderID == "" || req.ItemID == "" {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "请提供有效的 provider_id 与 item_id"})
		return
	}

	p, ok := providers.Get(req.ProviderID)
	if !ok {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "未知的服务商: " + req.ProviderID})
		return
	}

	buyer, ok := p.(providers.MarketBuyer)
	if !ok {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "服务商不支持一键购买: " + req.ProviderID})
		return
	}

	if err := buyer.BuyMarketItem(r.Context(), req.ItemID); err != nil {
		respondJSON(w, http.StatusBadRequest, map[string]string{"error": "下单购买失败: " + err.Error()})
		return
	}

	audit.Record("rest_api", "market.buy_direct", req.ProviderID, map[string]interface{}{"item_id": req.ItemID}, "SUCCESS", "手动一键下单秒杀集市商品: "+req.ItemID, 0)
	respondJSON(w, http.StatusOK, map[string]string{"status": "success", "message": "购买指令已成功执行"})
}

func handleGetMarketStats(w http.ResponseWriter, r *http.Request) {
	stats := store.GetMarketStats()
	respondJSON(w, http.StatusOK, stats)
}

func handleGetSchedulerStatus(w http.ResponseWriter, r *http.Request) {
	if scheduler.GlobalScheduler == nil {
		scheduler.Init()
	}
	report := scheduler.GlobalScheduler.GetStatus()
	respondJSON(w, http.StatusOK, report)
}

func handleTriggerBurst(w http.ResponseWriter, r *http.Request) {
	if scheduler.GlobalScheduler == nil {
		scheduler.Init()
	}
	scheduler.GlobalScheduler.TriggerManualBurst(5 * time.Minute)
	audit.Record("rest_api", "scheduler.burst", "system", nil, "SUCCESS", "用户手动触发 5 分钟极速突发监控", 0)
	respondJSON(w, http.StatusOK, map[string]string{
		"status":  "success",
		"message": "已激活 5 分钟极速突发巡检模式 (5秒轮询)",
	})
}

func respondJSON(w http.ResponseWriter, code int, payload interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(payload)
}
