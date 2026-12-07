package lazycat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ashanzzz/personal-vps-monitor/pkg/core/config"
	"github.com/ashanzzz/personal-vps-monitor/pkg/providers"
	"github.com/mark3labs/mcp-go/server"
)

type LazyCatProvider struct {
	client      *Client
	defaultInst string
}

// ErrNotResidentialInstance 表示目标实例不是动态家宽出口机（不应执行 sync_egress.py 家宽巡检）。
var ErrNotResidentialInstance = errors.New("instance is not a residential egress instance")

func init() {
	providers.Register(&LazyCatProvider{})
}

func (p *LazyCatProvider) ID() string {
	return "lazycat"
}

func (p *LazyCatProvider) Name() string {
	return "懒猫云 (LazyCat Cloud)"
}

func (p *LazyCatProvider) Init(ctx context.Context, cfg *config.Config) error {
	p.client = NewClient(cfg.LazyCatToken, cfg.EffectiveLazyCatProxyURL())
	p.defaultInst = cfg.LazyCatInstance
	return nil
}

// ListInstances 实例查询（动态发现名下所有懒猫云实例）
func (p *LazyCatProvider) ListInstances(ctx context.Context) ([]providers.Instance, error) {
	if p.client == nil || p.client.token == "" {
		return []providers.Instance{}, nil
	}

	rawList, err := p.client.GetInstances(ctx)
	if err == nil && len(rawList) > 0 {
		// 每台实例都要再拉详情/流量/续费/密码，串行会让同步时长随实例数线性膨胀；
		// 这里按 4 路并发聚合，单台实例耗时不再累加。
		out := make([]providers.Instance, len(rawList))
		var wg sync.WaitGroup
		sem := make(chan struct{}, 4)
		for i, item := range rawList {
			wg.Add(1)
			go func(idx int, item InstanceListItem) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				out[idx] = p.buildInstanceFromListItem(ctx, item)
			}(i, item)
		}
		wg.Wait()
		return out, nil
	}

	if p.defaultInst == "" {
		return nil, fmt.Errorf("lazycat token missing or no instances found")
	}

	detail, err := p.client.GetInstanceDetail(ctx, p.defaultInst)
	if err != nil {
		return nil, err
	}

	countryCode := ""
	if detail.Host != nil {
		countryCode = detail.Host.CountryCode
	}
	fallbackItem := InstanceListItem{
		ID:           detail.ID,
		Name:         detail.Name,
		Status:       detail.Status,
		PackageName:  detail.PackageName,
		PlanName:     detail.PlanName,
		CPUCores:     detail.CPUCores,
		CPU:          detail.CPU,
		Memory:       detail.Memory,
		Disk:         detail.Disk,
		Region:       detail.Region,
		Host:         detail.Host,
		PortLimit:    detail.PortLimit,
		HostPublicIP: detail.HostPublicIP,
		NatPublicIP:  detail.NatPublicIP,
		ExpiresAt:    detail.ExpiresAt,
	}
	_ = countryCode
	return []providers.Instance{p.enrichInstance(ctx, fallbackItem, detail)}, nil
}

func (p *LazyCatProvider) buildInstanceFromListItem(ctx context.Context, item InstanceListItem) providers.Instance {
	detail, _ := p.client.GetInstanceDetail(ctx, strconv.Itoa(item.ID))
	return p.enrichInstance(ctx, item, detail)
}

func (p *LazyCatProvider) enrichInstance(ctx context.Context, item InstanceListItem, detail *InstanceDetailResponse) providers.Instance {
	ip := item.HostPublicIP
	if ip == "" {
		ip = item.NatPublicIP
	}

	pkgName := item.PackageName
	planName := item.PlanName
	rawRegion := item.Region
	hostInfo := item.Host
	portLimit := item.PortLimit
	portCount := 0
	sshPort := 0

	cores := item.CPUCores
	cpuRaw := item.CPU
	memMB := item.Memory

	if detail != nil {
		if pkgName == "" {
			pkgName = detail.PackageName
		}
		if planName == "" {
			planName = detail.PlanName
		}
		if rawRegion == "" {
			rawRegion = detail.Region
		}
		if hostInfo == nil {
			hostInfo = detail.Host
		}
		if ip == "" {
			if detail.HostPublicIP != "" {
				ip = detail.HostPublicIP
			} else if detail.NatPublicIP != "" {
				ip = detail.NatPublicIP
			}
		}
		portCount = len(detail.PortMappings)
		if portLimit == 0 && detail.PortLimit > 0 {
			portLimit = detail.PortLimit
		}
		for _, pm := range detail.PortMappings {
			if pm.PrivatePort == 22 && pm.PublicPort > 0 && strings.EqualFold(pm.Protocol, "tcp") {
				sshPort = pm.PublicPort
				break
			}
		}
		if cores <= 0 {
			cores = detail.CPUCores
		}
		if cpuRaw <= 0 {
			cpuRaw = detail.CPU
		}
		if memMB <= 0 {
			memMB = detail.Memory
		}
	}

	if cores <= 0 && cpuRaw >= 100 {
		cores = cpuRaw / 100
	}
	cpuStr := ""
	if cores > 0 {
		cpuStr = fmt.Sprintf("%d核", cores)
	}
	memStr := ""
	if memMB > 0 {
		memStr = fmt.Sprintf("%d MB", memMB)
	}

	countryCode := ""
	if hostInfo != nil {
		countryCode = hostInfo.CountryCode
	}
	region := detectLazyCatRegion(countryCode, pkgName, planName, item.Name, rawRegion)

	nodeName := ""
	if hostInfo != nil {
		nodeName = hostInfo.Name
	}

	category := "固定出口"
	if isResidential(pkgName, planName, item.Name) {
		category = "全球家宽"
	}

	trafficUsed := ""
	trafficTotal := ""
	trafficPercent := 0.0
	trafficResetDate := ""
	trafficResetPrice := 0.0
	userBalance := 0.0
	rootPassword := ""
	renewPrice := 0.0
	autoRenew := false
	billingCycle := 1

	if p.client != nil && p.client.token != "" {
		// 四个补充接口彼此独立，串行调用会让单台实例耗时累加到 12s+；
		// 并发后每个 goroutine 只写自己的局部变量，无共享写。
		var wg sync.WaitGroup
		wg.Add(4)
		go func() {
			defer wg.Done()
			if traffic, trErr := p.client.GetInstanceTraffic(ctx, item.ID); trErr == nil && traffic != nil {
				trafficUsed = traffic.MonthlyUsedFormatted
				trafficTotal = traffic.MonthlyLimitFormatted
				trafficPercent = traffic.Percentage
				trafficResetDate = traffic.PeriodEnd
			}
		}()
		go func() {
			defer wg.Done()
			if quote, qErr := p.client.GetTrafficResetQuote(ctx, item.ID); qErr == nil && quote != nil {
				trafficResetPrice = quote.Price
				userBalance = quote.Balance
			}
		}()
		go func() {
			defer wg.Done()
			if pwd, pErr := p.client.GetInstancePassword(ctx, item.ID); pErr == nil && pwd != "" {
				rootPassword = pwd
			}
		}()
		go func() {
			defer wg.Done()
			if billing, bErr := p.client.GetInstanceBilling(ctx, item.ID); bErr == nil && billing != nil {
				renewPrice = billing.Billing.Price
				autoRenew = billing.Billing.AutoRenew
				if billing.Billing.BillingCycle > 0 {
					billingCycle = billing.Billing.BillingCycle
				}
			}
		}()
		wg.Wait()
	}
	cycleMonths, cycleName, monthlyPrice := providers.FormatCycle(billingCycle, renewPrice)

	return providers.Instance{
		ProviderID:        p.ID(),
		ID:                strconv.Itoa(item.ID),
		Name:              item.Name,
		IP:                ip,
		IPv4:              ip,
		SSHUser:           "root",
		SSHPassword:       rootPassword,
		RootPassword:      rootPassword,
		SSHPort:           sshPort,
		Status:            item.Status,
		Region:            region,
		Category:          category,
		Package:           pkgName,
		Plan:              planName,
		Node:              nodeName,
		CPU:               cpuStr,
		Memory:            memStr,
		TrafficUsed:       trafficUsed,
		TrafficTotal:      trafficTotal,
		TrafficPercent:    trafficPercent,
		TrafficResetDate:  trafficResetDate,
		TrafficResetPrice: trafficResetPrice,
		UserBalance:       userBalance,
		RenewPrice:        renewPrice,
		Cycle:             cycleMonths,
		CycleName:         cycleName,
		MonthlyPrice:      monthlyPrice,
		AutoRenew:         autoRenew,
		PortCount:         portCount,
		PortLimit:         portLimit,
		ExpireDate:        item.ExpiresAt,
	}
}

func detectLazyCatRegion(countryCode, pkg, plan, name, rawRegion string) string {
	combined := strings.ToUpper(strings.TrimSpace(countryCode + " " + pkg + " " + plan + " " + name + " " + rawRegion))
	switch {
	case strings.Contains(combined, "HKG") || strings.Contains(combined, "HKT") || strings.Contains(combined, "HK-") || strings.Contains(combined, "-HK") || strings.Contains(combined, "HONG KONG") || strings.Contains(combined, "香港") || strings.EqualFold(strings.TrimSpace(countryCode), "HK"):
		return "香港"
	case strings.Contains(combined, "TOKYO") || strings.Contains(combined, "JAPAN") || strings.Contains(combined, "JP-") || strings.Contains(combined, "-JP") || strings.Contains(combined, "日本") || strings.EqualFold(strings.TrimSpace(countryCode), "JP"):
		return "日本"
	case strings.Contains(combined, "SINGAPORE") || strings.Contains(combined, "SG-") || strings.Contains(combined, "-SG") || strings.Contains(combined, "新加坡") || strings.Contains(combined, "狮城") || strings.EqualFold(strings.TrimSpace(countryCode), "SG"):
		return "新加坡"
	case strings.Contains(combined, "TAIWAN") || strings.Contains(combined, "TW-") || strings.Contains(combined, "-TW") || strings.Contains(combined, "台湾") || strings.Contains(combined, "HINET") || strings.EqualFold(strings.TrimSpace(countryCode), "TW"):
		return "台湾"
	case strings.Contains(combined, "KOREA") || strings.Contains(combined, "KR-") || strings.Contains(combined, "-KR") || strings.Contains(combined, "韩国") || strings.EqualFold(strings.TrimSpace(countryCode), "KR"):
		return "韩国"
	case strings.Contains(combined, "UNITED STATES") || strings.Contains(combined, "US-") || strings.Contains(combined, "-US") || strings.Contains(combined, "美国") || strings.EqualFold(strings.TrimSpace(countryCode), "US"):
		return "美国"
	case strings.Contains(combined, "PHILIPPINES") || strings.Contains(combined, "PH-") || strings.Contains(combined, "-PH") || strings.Contains(combined, "菲律宾") || strings.EqualFold(strings.TrimSpace(countryCode), "PH"):
		return "菲律宾"
	case strings.TrimSpace(rawRegion) != "":
		return strings.TrimSpace(rawRegion)
	case strings.TrimSpace(countryCode) != "":
		return strings.ToUpper(strings.TrimSpace(countryCode))
	case isResidential(pkg, plan, name):
		return "全球家宽"
	default:
		return "NAT节点"
	}
}

// isResidential 判断懒猫云实例是否属于「全球家宽」多出口网关。
//
// 权威依据是套餐/方案（packageName / planName），不是实例名里的营销词：
//   - Global Basic / Global Residential ...   -> 家宽
//   - HKG-Premium Basic / *-Premium ...        -> 固定出口线路机
//
// 实测：11433 套餐 Global Basic（家宽网关）；10919/10674 套餐 HKG-Premium 3 +
// 方案 HKG-Premium Basic（香港固定出口线路机）。后者名字里带「大杯」也不影响判定。
func isResidential(pkg, plan, name string) bool {
	combined := strings.ToLower(strings.TrimSpace(pkg + " " + plan))
	if strings.Contains(combined, "premium") {
		return false
	}
	if strings.Contains(combined, "global") || strings.Contains(combined, "residential") || strings.Contains(combined, "家宽") {
		return true
	}
	// 套餐/方案缺失时才看名字兜底
	n := strings.ToLower(name)
	return strings.Contains(n, "家宽") || strings.Contains(n, "residential") || strings.Contains(n, "global")
}

// ListPortMappings 端口映射查询
func (p *LazyCatProvider) ListPortMappings(ctx context.Context, instanceID string) ([]providers.PortMapping, error) {
	if p.client == nil || p.client.token == "" {
		return []providers.PortMapping{}, nil
	}
	if instanceID == "" {
		instanceID = p.defaultInst
	}
	detail, err := p.client.GetInstanceDetail(ctx, instanceID)
	if err != nil {
		return []providers.PortMapping{}, nil
	}

	res := make([]providers.PortMapping, 0, len(detail.PortMappings))
	for _, m := range detail.PortMappings {
		res = append(res, providers.PortMapping{
			ID:          m.ID,
			Protocol:    m.Protocol,
			PrivatePort: m.PrivatePort,
			PublicPort:  m.PublicPort,
			Remark:      m.Remark,
		})
	}
	return res, nil
}

// AddPortMapping 增加端口映射
func (p *LazyCatProvider) AddPortMapping(ctx context.Context, instanceID string, privatePort int, protocol, remark string) (*providers.PortMapping, error) {
	if instanceID == "" {
		instanceID = p.defaultInst
	}
	id, pub, err := p.client.AddPortMapping(ctx, instanceID, privatePort, protocol, remark)
	if err != nil {
		return nil, err
	}
	if id == 0 && pub > 0 {
		if detail, derr := p.client.GetInstanceDetail(ctx, instanceID); derr == nil && detail != nil {
			for _, m := range detail.PortMappings {
				if m.PublicPort == pub && m.PrivatePort == privatePort {
					id = m.ID
					break
				}
			}
		}
	}
	ClearEgressCache(instanceID)

	return &providers.PortMapping{
		ID:          id,
		Protocol:    protocol,
		PrivatePort: privatePort,
		PublicPort:  pub,
		Remark:      remark,
	}, nil
}

// DeletePortMapping 删除端口映射
func (p *LazyCatProvider) DeletePortMapping(ctx context.Context, instanceID string, mappingID int) error {
	if instanceID == "" {
		instanceID = p.defaultInst
	}
	if err := p.client.DeletePortMapping(ctx, instanceID, mappingID); err != nil {
		return err
	}
	ClearEgressCache(instanceID)
	return nil
}

// SyncEgress 通过纯 Go 原生 WebSocket 终端触发小鸡家宽出口凭据巡检与 sing-box 热重载（后台 setsid + flock 防并发 + 短轮询抗 WS 抖动）
func (p *LazyCatProvider) SyncEgress(ctx context.Context) error {
	return p.SyncEgressForInstance(ctx, "")
}

// SyncEgressForInstance 针对指定懒猫家宽实例触发出口巡检与 sing-box 热重载
func (p *LazyCatProvider) SyncEgressForInstance(ctx context.Context, instanceID string) error {
	if p.client == nil || p.client.token == "" {
		return fmt.Errorf("lazycat client not initialized")
	}
	instID := strings.TrimSpace(instanceID)
	if instID == "" {
		if rawList, err := p.client.GetInstances(ctx); err == nil {
			for _, item := range rawList {
				if isResidential(item.PackageName, item.PlanName, item.Name) {
					instID = strconv.Itoa(item.ID)
					break
				}
			}
		}
	}
	if instID == "" {
		instID = p.defaultInst
	}
	if instID == "" {
		instID = "11433"
	}

	// 固定出口机（如 HKG-3 / 10674）无 python3，且不跑家宽拨号巡检，必须硬拦。
	if rawList, err := p.client.GetInstances(ctx); err == nil {
		for _, item := range rawList {
			if strconv.Itoa(item.ID) == instID && !isResidential(item.PackageName, item.PlanName, item.Name) {
				return fmt.Errorf("%w: instance %s (%s / %s)", ErrNotResidentialInstance, instID, item.PackageName, item.PlanName)
			}
		}
	}

	// 若尚未运行，则在后台以 setsid + sleep 1 确认彻底脱离 PTY 后才关闭首条 WS；使用 ^ 锚点防止 pgrep -f 自匹配 sh -c
	const syncPattern = `^python3 /opt/lazycat-multi-egress/sync_egress\.py`
	startCmd := "if pgrep -f '" + syncPattern + "' >/dev/null 2>&1; then echo 'ALREADY_RUNNING'; else nohup setsid python3 /opt/lazycat-multi-egress/sync_egress.py >> /var/log/lazycat-cron.log 2>&1 </dev/null & sleep 1; pgrep -f '" + syncPattern + "' >/dev/null 2>&1 && echo 'STARTED' || echo 'START_FAILED'; fi"
	startRes, err := p.client.ExecTerminalCommandWithResult(ctx, instID, startCmd, 15*time.Second)
	if err != nil {
		return fmt.Errorf("trigger sync egress failed: %w", err)
	}
	if startRes.ExitCode != 0 || strings.Contains(startRes.Output, "START_FAILED") {
		return fmt.Errorf("trigger sync egress failed (exit=%d): %s", startRes.ExitCode, startRes.Output)
	}

	// 短轮询确认容器内 sync_egress.py 完整结束（单次 WS 仅耗时 ~1s，可容忍偶发 WS 抖动）
	deadline := time.Now().Add(165 * time.Second)
	consecutiveErrors := 0
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(6 * time.Second):
		}

		pollRes, pollErr := p.client.ExecTerminalCommandWithResult(ctx, instID, "pgrep -f '"+syncPattern+"' >/dev/null 2>&1 && echo RUNNING || echo IDLE", 12*time.Second)
		if pollErr != nil {
			consecutiveErrors++
			if consecutiveErrors >= 5 {
				return fmt.Errorf("sync egress poll failed repeatedly: %w", pollErr)
			}
			continue
		}
		consecutiveErrors = 0
		if strings.Contains(pollRes.Output, "IDLE") {
			ClearEgressCache(instID)
			go func(id string) {
				notifyCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				NotifyVPNProbeResidentialRefresh(notifyCtx, id, "sync_egress")
			}(instID)
			return nil
		}
	}
	return fmt.Errorf("sync egress timed out waiting for container script completion")
}

// NotifyVPNProbeResidentialRefresh 在家宽出口或端口变化后通知下游 vpn-probe 刷新家宽订阅与探测（未配置 VPN_PROBE_URL 时静默跳过）。
func NotifyVPNProbeResidentialRefresh(ctx context.Context, instanceID, reason string) {
	cfg := config.Get()
	if cfg == nil || strings.TrimSpace(cfg.VPNProbeURL) == "" {
		return
	}
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.VPNProbeURL), "/")
	endpoint := baseURL + "/api/monitor/residential/refresh?probe=true"
	bodyBytes, _ := json.Marshal(map[string]string{
		"source":      "vps-hub",
		"instance_id": instanceID,
		"reason":      reason,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if tok := strings.TrimSpace(cfg.VPNProbeToken); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	client := &http.Client{Timeout: 12 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		log.Printf("[LazyCat] Notify vpn-probe refresh failed (%s): %v", reason, err)
		return
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 300 {
		log.Printf("[LazyCat] Notify vpn-probe refresh returned HTTP %d (%s)", resp.StatusCode, reason)
	}
}

// DoCheckin 执行懒猫云每日签到打卡并获取积分
func (p *LazyCatProvider) DoCheckin(ctx context.Context) (*providers.CheckinResult, error) {
	if p.client == nil {
		return nil, fmt.Errorf("lazycat client not initialized")
	}

	accountStr := "ashanzzz"
	if u, err := p.client.GetUserInfo(ctx); err == nil && u.User.Username != "" {
		if u.User.Email != "" {
			accountStr = fmt.Sprintf("%s (%s)", u.User.Username, u.User.Email)
		} else {
			accountStr = u.User.Username
		}
	}

	res, err := p.client.Checkin(ctx)
	if err != nil {
		return nil, err
	}

	reward := ""
	if res.Points > 0 {
		reward = fmt.Sprintf("+%d 积分", res.Points)
	}

	msg := res.Message
	if res.Outcome == "duplicate" || strings.Contains(msg, "已签到") {
		msg = "当天已签到 (请勿重复打卡)"
	}

	return &providers.CheckinResult{
		Success: res.Success,
		Message: msg,
		Reward:  reward,
		Website: "https://dash.lazycat.wiki",
		Account: accountStr,
	}, nil
}

func formatTrafficBytes(bytes int64) string {
	if bytes <= 0 {
		return "0 B"
	}
	const (
		KB = int64(1024)
		MB = int64(1024 * 1024)
		GB = int64(1024 * 1024 * 1024)
		TB = int64(1024 * 1024 * 1024 * 1024)
	)
	fb := float64(bytes)
	switch {
	case bytes >= TB && bytes%TB == 0:
		return fmt.Sprintf("%d TB", bytes/TB)
	case bytes >= TB:
		return fmt.Sprintf("%.2f TB", fb/float64(TB))
	case bytes >= GB && bytes%GB == 0:
		return fmt.Sprintf("%d GB", bytes/GB)
	case bytes >= GB:
		return fmt.Sprintf("%.2f GB", fb/float64(GB))
	case bytes >= MB && bytes%MB == 0:
		return fmt.Sprintf("%d MB", bytes/MB)
	case bytes >= MB:
		return fmt.Sprintf("%.2f MB", fb/float64(MB))
	case bytes >= KB:
		return fmt.Sprintf("%.1f KB", fb/float64(KB))
	default:
		return fmt.Sprintf("%d B", bytes)
	}
}

// ListMarketItems 实现 providers.MarketLister 接口，动态全量分页获取懒猫云二手市场在售挂单
func (p *LazyCatProvider) ListMarketItems(ctx context.Context) ([]providers.MarketItem, error) {
	if p.client == nil || p.client.token == "" {
		return []providers.MarketItem{}, nil
	}

	rawList, err := p.client.GetAllMarketListings(ctx)
	if err != nil {
		return nil, err
	}

	items := make([]providers.MarketItem, 0, len(rawList))
	for _, it := range rawList {
		price := it.SalePrice
		name := it.Title
		if name == "" {
			name = it.InstanceName
		}
		loc := it.Snapshot.RegionName
		if loc == "" {
			loc = it.Snapshot.RegionCode
		}
		if loc == "" {
			loc = "全球节点"
		}
		bw := ""
		if it.Snapshot.BandwidthMbps > 0 {
			bw = fmt.Sprintf("%d Mbps", it.Snapshot.BandwidthMbps)
		}
		cfgDesc := ""
		if it.Snapshot.Memory > 0 {
			cfgDesc = fmt.Sprintf("%d MB 内存", it.Snapshot.Memory)
		}
		if it.Snapshot.CPUCores > 0 {
			if cfgDesc != "" {
				cfgDesc = fmt.Sprintf("%d核 / %s", it.Snapshot.CPUCores, cfgDesc)
			} else {
				cfgDesc = fmt.Sprintf("%d核", it.Snapshot.CPUCores)
			}
		}
		if it.Remark != "" {
			if cfgDesc != "" {
				cfgDesc = fmt.Sprintf("%s (%s)", cfgDesc, it.Remark)
			} else {
				cfgDesc = it.Remark
			}
		}

		sla := it.Snapshot.SLA
		if sla == "" {
			sla = "99.9%"
		}
		ipDetail := ""
		if it.Snapshot.IPStatus != "" {
			ipDetail = fmt.Sprintf("IP: %s", it.Snapshot.IPStatus)
		}
		portLimit := it.Snapshot.PortLimit
		if portLimit == 0 {
			portLimit = 10
		}

		cpuStr := ""
		if it.Snapshot.CPUCores > 0 {
			cpuStr = fmt.Sprintf("%dC", it.Snapshot.CPUCores)
		} else if it.Snapshot.CPU > 0 {
			cpuStr = fmt.Sprintf("%dC", it.Snapshot.CPU)
		}
		memStr := ""
		if it.Snapshot.Memory > 0 {
			memStr = fmt.Sprintf("%dM", it.Snapshot.Memory)
		}
		diskStr := ""
		if it.Snapshot.Disk > 0 {
			diskStr = fmt.Sprintf("%dG", it.Snapshot.Disk)
		}
		usedBytes, _ := strconv.ParseInt(it.Snapshot.MonthlyTrafficUsed, 10, 64)
		limitBytes, _ := strconv.ParseInt(it.Snapshot.MonthlyTrafficLimit, 10, 64)

		flowTotalStr := it.Snapshot.MonthlyTrafficLimit
		if limitBytes > 0 {
			flowTotalStr = formatTrafficBytes(limitBytes)
		}

		flowUsedStr := ""
		if limitBytes > 0 && usedBytes >= 0 {
			flowUsedStr = fmt.Sprintf("%s / %s", formatTrafficBytes(usedBytes), formatTrafficBytes(limitBytes))
		} else if usedBytes > 0 {
			flowUsedStr = formatTrafficBytes(usedBytes)
		}

		cycleMonths, cycleName, monthlyPrice := providers.FormatCycle(it.Snapshot.BillingCycle, it.Snapshot.RenewalPrice)

		items = append(items, providers.MarketItem{
			ProviderID:      p.ID(),
			ID:              strconv.Itoa(it.ID),
			Name:            name,
			Price:           price,
			RenewalPrice:    it.Snapshot.RenewalPrice,
			MonthlyPrice:    monthlyPrice,
			Cycle:           cycleMonths,
			CycleName:       cycleName,
			DiscountPercent: it.Snapshot.RenewalDiscountPercent,
			ResetPrice:      0,
			FlowUsed:        flowUsedStr,
			SellerUsername:  it.SellerUsername,
			SellerUserID:    it.SellerUserID,
			Location:        loc,
			NodeName:        it.Snapshot.NodeName,
			Bandwidth:       bw,
			PortLimit:       portLimit,
			ConfigDesc:      cfgDesc,
			CPU:             cpuStr,
			Memory:          memStr,
			Disk:            diskStr,
			TrafficTotal:    flowTotalStr,
			Detail:          ipDetail,
			SLA:             sla,
			CreatedAt:       it.CreatedAt,
			CanBuy:          it.CanBuy,
			MarketType:      "secondhand",
			BargainTag:      "🏷️ 懒猫二手",
		})
	}
	return items, nil
}

// BuyMarketItem 购买二手集市商品
func (p *LazyCatProvider) BuyMarketItem(ctx context.Context, itemID string) error {
	if p.client == nil {
		return fmt.Errorf("lazycat client not initialized")
	}
	id, err := strconv.Atoi(itemID)
	if err != nil {
		return fmt.Errorf("invalid lazycat item id: %s", itemID)
	}
	return p.client.BuyMarketListing(ctx, id)
}

// ListStoreProducts 实现 providers.StoreLister 接口，动态获取懒猫云官方在售套餐 (全量 42+ 款真实规格)
func (p *LazyCatProvider) ListStoreProducts(ctx context.Context) ([]providers.StoreProduct, error) {
	if p.client == nil {
		return []providers.StoreProduct{}, nil
	}

	pkgs, err := p.client.GetPublicPackages(ctx)
	if err != nil {
		return nil, err
	}

	res := make([]providers.StoreProduct, 0, len(pkgs))
	for _, pkg := range pkgs {
		priceStr := "¥--/月"
		cfgDesc := pkg.Description
		bandwidth := pkg.LimitsEgress
		if bandwidth == "" {
			bandwidth = "共享带宽"
		}
		cpuStr := ""
		memStr := ""
		diskStr := ""
		if len(pkg.Plans) > 0 {
			minPrice := pkg.Plans[0].PriceCents
			if minPrice == 0 && pkg.Plans[0].MonthlyPrice > 0 {
				minPrice = pkg.Plans[0].MonthlyPrice
			}
			p0 := pkg.Plans[0]
			priceStr = fmt.Sprintf("¥%.2f/月起", float64(minPrice)/100.0)
			cfgDesc = fmt.Sprintf("%d核 / %dMB 内存 / %dMB 磁盘 (%s)", p0.CPUCores, p0.MemoryMB, p0.DiskMB, pkg.Description)
			if p0.CPUCores > 0 {
				cpuStr = fmt.Sprintf("%dC", p0.CPUCores)
			}
			if p0.MemoryMB > 0 {
				memStr = fmt.Sprintf("%dM", p0.MemoryMB)
			}
			if p0.DiskMB > 0 {
				if p0.DiskMB >= 1024 {
					diskStr = fmt.Sprintf("%dG", p0.DiskMB/1024)
				} else {
					diskStr = fmt.Sprintf("%dM", p0.DiskMB)
				}
			}
		}
		loc := "日本/香港/海外"
		nameUpper := strings.ToUpper(pkg.Name)
		if strings.Contains(nameUpper, "HK") || strings.Contains(pkg.Name, "香港") {
			loc = "中国香港"
		} else if strings.Contains(nameUpper, "JP") || strings.Contains(pkg.Name, "日本") || strings.Contains(nameUpper, "TOKYO") {
			loc = "日本东京"
		} else if strings.Contains(nameUpper, "SG") || strings.Contains(pkg.Name, "狮城") || strings.Contains(pkg.Name, "新加坡") {
			loc = "新加坡"
		} else if strings.Contains(nameUpper, "US") || strings.Contains(pkg.Name, "美") || strings.Contains(pkg.Name, "Frontier") {
			loc = "美国"
		} else if strings.Contains(nameUpper, "TW") || strings.Contains(pkg.Name, "台湾") {
			loc = "中国台湾"
		} else if strings.Contains(nameUpper, "PH") || strings.Contains(pkg.Name, "菲律宾") {
			loc = "菲律宾"
		}

		trafficTotal := pkg.LimitsIngress
		if trafficTotal == "" {
			trafficTotal = "不限"
		}

		res = append(res, providers.StoreProduct{
			ID:           fmt.Sprintf("lz-pkg-%d", pkg.ID),
			ProviderID:   p.ID(),
			Name:         pkg.Name,
			Location:     loc,
			Bandwidth:    bandwidth,
			ConfigDesc:   cfgDesc,
			CPU:          cpuStr,
			Memory:       memStr,
			Disk:         diskStr,
			TrafficTotal: trafficTotal,
			Price:        priceStr,
			InStock:      !pkg.SoldOut,
		})
	}
	return res, nil
}

// GetPublicPackages 获取懒猫云官方在售套餐真实列表 (无需鉴权，全量 42+ 套餐)
func (p *LazyCatProvider) GetPublicPackages(ctx context.Context) ([]PublicPackage, error) {
	if p.client == nil {
		return []PublicPackage{}, nil
	}
	return p.client.GetPublicPackages(ctx)
}

func (p *LazyCatProvider) RegisterMCPTools(s *server.MCPServer) error {
	return registerTools(s, p)
}

func (p *LazyCatProvider) Client() *Client {
	return p.client
}

func (p *LazyCatProvider) ProxyTerminalWebSocket(w http.ResponseWriter, r *http.Request, instanceID string) error {
	if p.client == nil {
		return fmt.Errorf("lazycat client not initialized")
	}
	return p.client.ProxyTerminalWebSocket(w, r, instanceID)
}

func (p *LazyCatProvider) ExecTerminalCommand(ctx context.Context, instanceID, cmd string, timeout time.Duration) (string, error) {
	if p.client == nil {
		return "", fmt.Errorf("lazycat client not initialized")
	}
	return p.client.ExecTerminalCommand(ctx, instanceID, cmd, timeout)
}

func (p *LazyCatProvider) ExecTerminalCommandWithResult(ctx context.Context, instanceID, cmd string, timeout time.Duration) (*TerminalExecResult, error) {
	if p.client == nil {
		return nil, fmt.Errorf("lazycat client not initialized")
	}
	return p.client.ExecTerminalCommandWithResult(ctx, instanceID, cmd, timeout)
}

// ExecInstanceCommand 实现 providers.TerminalExecutor 接口，供 sshexec 等核心引擎统一调度懒猫 NAT 容器命令
func (p *LazyCatProvider) ExecInstanceCommand(ctx context.Context, instanceID, cmd string, timeout time.Duration) (*providers.TerminalExecResult, error) {
	if p.client == nil {
		return nil, fmt.Errorf("lazycat client not initialized")
	}
	res, err := p.client.ExecTerminalCommandWithResult(ctx, instanceID, cmd, timeout)
	if err != nil {
		return nil, err
	}
	return &providers.TerminalExecResult{
		Output:     res.Output,
		ExitCode:   res.ExitCode,
		DurationMs: res.DurationMs,
	}, nil
}

func (p *LazyCatProvider) FetchFleetTelemetry(ctx context.Context, forceRefresh bool) ([]FleetNode, error) {
	if p.client == nil {
		return nil, fmt.Errorf("lazycat client not initialized")
	}
	return p.client.FetchFleetTelemetry(ctx, forceRefresh)
}

func (p *LazyCatProvider) GetContainerEgressNodes(ctx context.Context, instanceID string, forceRefresh bool) ([]EgressNode, error) {
	if p.client == nil {
		return nil, fmt.Errorf("lazycat client not initialized")
	}
	return p.client.GetContainerEgressNodes(ctx, instanceID, forceRefresh)
}

func (p *LazyCatProvider) GetEnrichedEgressNodes(ctx context.Context, instanceID string, forceRefresh bool) ([]EgressNode, string, error) {
	if p.client == nil {
		return nil, "", fmt.Errorf("lazycat client not initialized")
	}
	return p.client.GetEnrichedEgressNodes(ctx, instanceID, forceRefresh)
}

func (p *LazyCatProvider) ExportEgressSubscriptions(ctx context.Context, opts SubscriptionExportOptions) (*EgressSubscriptionBundle, error) {
	if p.client == nil {
		return nil, fmt.Errorf("lazycat client not initialized")
	}
	return p.client.ExportEgressSubscriptions(ctx, opts)
}

func (p *LazyCatProvider) GetInstanceDetail(ctx context.Context, instanceID string) (*InstanceDetailResponse, error) {
	if p.client == nil {
		return nil, fmt.Errorf("lazycat client not initialized")
	}
	return p.client.GetInstanceDetail(ctx, instanceID)
}

func (p *LazyCatProvider) Login(ctx context.Context, username, password, totpCode string) (token string, need2FA bool, msg string, err error) {
	if p.client == nil {
		p.client = NewClient("", config.Global.EffectiveLazyCatProxyURL())
	}
	return p.client.Login(ctx, username, password, totpCode)
}

func (p *LazyCatProvider) SetToken(token string) {
	if p.client == nil {
		p.client = NewClient(token, config.Global.EffectiveLazyCatProxyURL())
	} else {
		p.client.token = token
	}
}
