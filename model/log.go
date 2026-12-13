package model

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/types"

	"github.com/gin-gonic/gin"

	"gorm.io/gorm"
)

func applyExplicitLogTextFilter(tx *gorm.DB, column string, value string) (*gorm.DB, error) {
	if value == "" {
		return tx, nil
	}
	if strings.Contains(value, "%") {
		condition, pattern, err := buildLogLikeCondition(column, value)
		if err != nil {
			return nil, err
		}
		return tx.Where(condition, pattern), nil
	}
	return tx.Where(column+" = ?", value), nil
}

func buildLogLikeCondition(column string, value string) (string, string, error) {
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		pattern, err := sanitizeClickHouseLikePattern(value)
		if err != nil {
			return "", "", err
		}
		return column + " LIKE ?", pattern, nil
	}

	pattern, err := sanitizeLikePattern(value)
	if err != nil {
		return "", "", err
	}
	return column + " LIKE ? ESCAPE '!'", pattern, nil
}

func sanitizeClickHouseLikePattern(input string) (string, error) {
	input = strings.ReplaceAll(input, `\`, `\\`)
	input = strings.ReplaceAll(input, `_`, `\_`)

	if err := validateLikePattern(input); err != nil {
		return "", err
	}
	return input, nil
}

type Log struct {
	Id                int    `json:"id" gorm:"index:idx_created_at_id,priority:2;index:idx_user_id_id,priority:2"`
	UserId            int    `json:"user_id" gorm:"index;index:idx_user_id_id,priority:1"`
	CreatedAt         int64  `json:"created_at" gorm:"bigint;index:idx_created_at_id,priority:1;index:idx_created_at_type"`
	Type              int    `json:"type" gorm:"index:idx_created_at_type"`
	Content           string `json:"content"`
	Username          string `json:"username" gorm:"index;index:index_username_model_name,priority:2;default:''"`
	TokenName         string `json:"token_name" gorm:"index;default:''"`
	ModelName         string `json:"model_name" gorm:"index;index:index_username_model_name,priority:1;default:''"`
	Quota             int    `json:"quota" gorm:"default:0"`
	PromptTokens      int    `json:"prompt_tokens" gorm:"default:0"`
	CompletionTokens  int    `json:"completion_tokens" gorm:"default:0"`
	UseTime           int    `json:"use_time" gorm:"default:0"`
	IsStream          bool   `json:"is_stream"`
	ChannelId         int    `json:"channel" gorm:"index"`
	ChannelName       string `json:"channel_name" gorm:"->"`
	TokenId           int    `json:"token_id" gorm:"default:0;index"`
	Group             string `json:"group" gorm:"index"`
	Ip                string `json:"ip" gorm:"index;default:''"`
	RequestId         string `json:"request_id,omitempty" gorm:"type:varchar(64);index:idx_logs_request_id;default:''"`
	UpstreamRequestId string `json:"upstream_request_id,omitempty" gorm:"type:varchar(128);index:idx_logs_upstream_request_id;default:''"`
	Other             string `json:"other"`
	// BaseQuota is Quota before group and channel ratios: the official-price
	// amount a channel's cost ratio applies to. Admin aggregation input only.
	BaseQuota int64 `json:"-" gorm:"default:0"`
	// ChannelCostRatio is the channel cost ratio that was in force when this
	// request was billed, stored as the scaled integer snapshot described in
	// channel_cost_ratio.go. Zero means no snapshot was recorded (a log written
	// before the column existed, or a path that had no ratio in context).
	//
	// This is a write-time snapshot, never a lookup: reading the channel's
	// current ratio at aggregation time would retroactively reprice settled
	// history every time an operator edits the channel. Admin aggregation only.
	ChannelCostRatio int64 `json:"-" gorm:"default:0"`
	// ChannelCostRatioEstimated marks ChannelCostRatio as back-filled rather
	// than observed. A true value means the ratio was inferred after the fact
	// (from the channel's current configuration, not from what this request
	// actually ran at), so cost totals built from it are an approximation and
	// must be identifiable as such in an audit. False means the value was
	// captured on the billing path.
	//
	// The invariant "estimated implies the value was inferred" is checkable in
	// SQL, which is the point of keeping it as its own column.
	ChannelCostRatioEstimated bool `json:"-" gorm:"default:false"`
}

// don't use iota, avoid change log type value
const (
	LogTypeUnknown = 0
	LogTypeTopup   = 1
	LogTypeConsume = 2
	LogTypeManage  = 3
	LogTypeSystem  = 4
	LogTypeError   = 5
	LogTypeRefund  = 6
	LogTypeLogin   = 7
)

const (
	channelQuotaAggregationBatchSize = 900
	logBaseQuotaBackfillBatchSize    = 500
)

// consumeLogBaseQuota recovers a consume log's official-price quota by
// dividing out the effective ratio recorded in its billing snapshot, falling
// back to the top-level group_ratio of logs written before that snapshot
// existed. It returns 0 when no usable ratio was recorded, since the charge
// alone cannot tell what the request cost at official price.
func consumeLogBaseQuota(quota int, other map[string]interface{}) int64 {
	if quota <= 0 || other == nil {
		return 0
	}
	ratio, _ := other["group_ratio"].(float64)
	if adminInfo, ok := other["admin_info"].(map[string]interface{}); ok {
		if billingRatios, ok := adminInfo["billing_ratios"].(map[string]interface{}); ok {
			if effectiveRatio, ok := billingRatios["effective_ratio"].(float64); ok {
				ratio = effectiveRatio
			}
		}
	}
	if ratio <= 0 || math.IsNaN(ratio) || math.IsInf(ratio, 0) {
		return 0
	}
	return int64(common.QuotaRound(float64(quota) / ratio))
}

// ChannelQuotaUsage totals a channel's consume logs over a time range:
// UsedQuota is what users were charged, BaseQuota the same requests at
// official price, and CostQuota what the upstream charged, priced with the
// channel cost ratio each request was billed under.
//
// CostQuota comes from the ratio snapshotted onto the logs themselves, never
// from the channel's current configuration. That is what makes a cost total
// stable: editing a channel's cost ratio, renaming it, or deleting it leaves
// the requests already settled priced exactly as they were.
type ChannelQuotaUsage struct {
	UsedQuota int64
	BaseQuota int64
	CostQuota int64
	// CostHasEstimate is true when any contributing log had no usable snapshot
	// and had to be priced at an inferred ratio, so the total is approximate.
	CostHasEstimate bool
}

// channelQuotaUsageRow is one per-ratio aggregation row. Grouping by the stored
// snapshot rather than summing a pre-multiplied column keeps the multiply in
// Go, where the project's quota rounding helpers apply, instead of in SQL
// where each dialect would round differently.
//
// ChannelId is populated only by the per-channel query; the fleet-wide query
// does not group by channel and leaves it zero.
type channelQuotaUsageRow struct {
	ChannelId                 int   `gorm:"column:channel_id"`
	ChannelCostRatio          int64 `gorm:"column:channel_cost_ratio"`
	ChannelCostRatioEstimated bool  `gorm:"column:channel_cost_ratio_estimated"`
	UsedQuotaSum              int64 `gorm:"column:used_quota_sum"`
	BaseQuotaSum              int64 `gorm:"column:base_quota_sum"`
}

// accumulate folds one aggregated row into a usage total, pricing its base
// quota at the ratio that row was billed under.
func (usage ChannelQuotaUsage) accumulate(row channelQuotaUsageRow) ChannelQuotaUsage {
	bucket := NewChannelCostRatioBucket(row.ChannelCostRatio, row.ChannelCostRatioEstimated)
	usage.UsedQuota += row.UsedQuotaSum
	usage.BaseQuota += row.BaseQuotaSum
	usage.CostQuota += bucket.CostQuota(row.BaseQuotaSum)
	if bucket.IsEstimate() {
		usage.CostHasEstimate = true
	}
	return usage
}

// channelQuotaUsageSelect is the shared projection of the channel-usage
// aggregates. Aliases differ from the column names on purpose: ClickHouse
// resolves an alias that shadows a column inside the aggregate itself.
const channelQuotaUsageSelect = "channel_id, channel_cost_ratio, channel_cost_ratio_estimated, " +
	"SUM(quota) AS used_quota_sum, SUM(base_quota) AS base_quota_sum"

func SumChannelQuotaUsage(ctx context.Context, channelIds []int, startTimestamp int64, endTimestamp int64) (map[int]ChannelQuotaUsage, error) {
	uniqueIds := make([]int, 0, len(channelIds))
	seen := make(map[int]struct{}, len(channelIds))
	for _, channelId := range channelIds {
		if channelId <= 0 {
			continue
		}
		if _, ok := seen[channelId]; ok {
			continue
		}
		seen[channelId] = struct{}{}
		uniqueIds = append(uniqueIds, channelId)
	}

	usageByChannel := make(map[int]ChannelQuotaUsage, len(uniqueIds))
	for start := 0; start < len(uniqueIds); start += channelQuotaAggregationBatchSize {
		end := min(start+channelQuotaAggregationBatchSize, len(uniqueIds))
		var rows []channelQuotaUsageRow
		err := LOG_DB.WithContext(ctx).
			Table("logs").
			Select(channelQuotaUsageSelect).
			Where("channel_id IN ?", uniqueIds[start:end]).
			Where("created_at >= ? AND created_at <= ?", startTimestamp, endTimestamp).
			Where("type = ?", LogTypeConsume).
			Group("channel_id, channel_cost_ratio, channel_cost_ratio_estimated").
			Scan(&rows).Error
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			usageByChannel[row.ChannelId] = usageByChannel[row.ChannelId].accumulate(row)
		}
	}

	return usageByChannel, nil
}

// UserCostQuota includes only costs verifiable from observed request-time
// snapshots. Incomplete history is excluded, never repriced from channels.
type UserCostQuota struct {
	CostQuota      int64
	CostIncomplete bool
}

type userCostQuotaRow struct {
	UserId                    int
	ChannelCostRatio          int64
	ChannelCostRatioEstimated *bool
	BaseQuotaMissing          bool
	BaseQuotaSum              int64
}

func SumUserCostQuota(ctx context.Context, userIds []int) (map[int]UserCostQuota, error) {
	uniqueIds := make([]int, 0, len(userIds))
	seen := make(map[int]struct{}, len(userIds))
	for _, userId := range userIds {
		if userId <= 0 {
			continue
		}
		if _, ok := seen[userId]; ok {
			continue
		}
		seen[userId] = struct{}{}
		uniqueIds = append(uniqueIds, userId)
	}

	// A zero charge may belong to a free user group despite nonzero upstream
	// cost. A nonpositive/NULL base therefore cannot prove an exact zero cost.
	const baseQuotaMissing = "CASE WHEN base_quota > 0 THEN 0 ELSE 1 END"
	usageByUser := make(map[int]UserCostQuota, len(uniqueIds))
	for start := 0; start < len(uniqueIds); start += channelQuotaAggregationBatchSize {
		end := min(start+channelQuotaAggregationBatchSize, len(uniqueIds))
		var rows []userCostQuotaRow
		err := LOG_DB.WithContext(ctx).
			Table("logs").
			Select("user_id, channel_cost_ratio, channel_cost_ratio_estimated, "+baseQuotaMissing+" AS base_quota_missing, SUM(base_quota) AS base_quota_sum").
			Where("user_id IN ?", uniqueIds[start:end]).
			Where("type = ?", LogTypeConsume).
			Group("user_id, channel_cost_ratio, channel_cost_ratio_estimated, " + baseQuotaMissing).
			Scan(&rows).Error
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			usage := usageByUser[row.UserId]
			bucket := NewChannelCostRatioBucket(row.ChannelCostRatio, row.ChannelCostRatioEstimated == nil || *row.ChannelCostRatioEstimated)
			if bucket.IsEstimate() || row.BaseQuotaMissing {
				usage.CostIncomplete = true
			} else {
				usage.CostQuota = common.AggregateQuotaRound(float64(usage.CostQuota + bucket.CostQuota(row.BaseQuotaSum)))
			}
			usageByUser[row.UserId] = usage
		}
	}
	return usageByUser, nil
}

// GlobalQuotaUsage totals consume logs across every channel in a time range,
// without consulting the channel table at all.
//
// This is deliberately not built on SumChannelQuotaUsage: that one takes a
// list of channel ids, and callers can only supply ids of channels that still
// exist. Deleting a channel would then erase its history from the total. Here
// the aggregation is scoped by time and log type only, so a renamed channel
// keeps its numbers and a deleted one keeps contributing to the totals.
type GlobalQuotaUsage struct {
	UsedQuota int64
	BaseQuota int64
	CostQuota int64
	Profit    int64
	// CostHasEstimate is true when every window's cost included at least one
	// inferred ratio, so the profit figure is approximate.
	CostHasEstimate bool
}

// QuotaUsageWindow is one reporting window of the global totals.
type QuotaUsageWindow struct {
	StartTimestamp int64
	// EndTimestamp is inclusive, matching how the log queries bound a range.
	EndTimestamp int64
	Usage        GlobalQuotaUsage
}

// SumGlobalQuotaUsage totals consume logs over one time range. startTimestamp
// of 0 means "since the beginning", matching the convention the log queries
// already use.
func SumGlobalQuotaUsage(ctx context.Context, startTimestamp int64, endTimestamp int64) (GlobalQuotaUsage, error) {
	var usage GlobalQuotaUsage
	query := LOG_DB.WithContext(ctx).
		Table("logs").
		Select("channel_cost_ratio, channel_cost_ratio_estimated, SUM(quota) AS used_quota_sum, SUM(base_quota) AS base_quota_sum").
		Where("type = ?", LogTypeConsume)
	if startTimestamp > 0 {
		query = query.Where("created_at >= ?", startTimestamp)
	}
	if endTimestamp > 0 {
		query = query.Where("created_at <= ?", endTimestamp)
	}
	var rows []channelQuotaUsageRow
	if err := query.Group("channel_cost_ratio, channel_cost_ratio_estimated").Scan(&rows).Error; err != nil {
		return GlobalQuotaUsage{}, err
	}
	for _, row := range rows {
		usage = usage.accumulate(row)
	}
	return usage, nil
}

// accumulate folds one aggregated row into the global total and derives the
// profit. Profit is what users were charged minus what the upstream charged;
// it is signed, because a heavily discounted group can legitimately sell below
// cost, and that is information the page exists to show.
func (usage GlobalQuotaUsage) accumulate(row channelQuotaUsageRow) GlobalQuotaUsage {
	bucket := NewChannelCostRatioBucket(row.ChannelCostRatio, row.ChannelCostRatioEstimated)
	usage.UsedQuota += row.UsedQuotaSum
	usage.BaseQuota += row.BaseQuotaSum
	usage.CostQuota += bucket.CostQuota(row.BaseQuotaSum)
	if bucket.IsEstimate() {
		usage.CostHasEstimate = true
	}
	usage.Profit = usage.UsedQuota - usage.CostQuota
	return usage
}

// BackfillLogBaseQuota fills base_quota and the channel cost ratio snapshot
// for consume logs written before those columns existed, so channel cost
// totals cover history. It returns how many logs were updated. ClickHouse log
// stores are skipped because row updates there are asynchronous whole-part
// mutations.
//
// The two columns have different fallbacks, so they are filled independently:
//
//   - base_quota comes only from the log's own billing snapshot. A log whose
//     snapshot carries no usable effective ratio stays at zero, because the
//     charge alone cannot reveal what the request cost at official price.
//   - channel_cost_ratio is preferred from the log's own billing snapshot
//     too, which is the ratio the request actually ran at and is therefore
//     immune to later repricing. Only when that snapshot has no usable
//     channel_ratio does it fall back to the channel's current configuration,
//     and such a row is marked estimated so an inferred value can never be
//     mistaken for an observed one.
//
// Both updates are keyed on the "not yet filled" sentinel, which keeps the
// pass idempotent: re-running it rewrites nothing.
func BackfillLogBaseQuota(ctx context.Context) (int, error) {
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		return 0, nil
	}
	updated := 0
	lastId := 0
	for {
		var rows []backfillLogQuotaRow
		err := LOG_DB.WithContext(ctx).
			Table("logs").
			Select("id, quota, base_quota, other, channel_id, channel_cost_ratio").
			Where("type = ? AND (base_quota = 0 OR channel_cost_ratio = 0) AND id > ?", LogTypeConsume, lastId).
			Order("id").
			Limit(logBaseQuotaBackfillBatchSize).
			Scan(&rows).Error
		if err != nil {
			return updated, err
		}
		if len(rows) == 0 {
			return updated, nil
		}
		lastId = rows[len(rows)-1].Id
		batchUpdated, err := backfillLogQuotaBatch(ctx, rows)
		if err != nil {
			return updated, err
		}
		updated += batchUpdated
	}
}

// backfillLogQuotaRow is one consume log whose snapshot columns are incomplete.
type backfillLogQuotaRow struct {
	Id               int
	Quota            int
	BaseQuota        int64
	Other            string
	ChannelId        int
	ChannelCostRatio int64
}

// backfillLogQuotaBatch fills the missing snapshot columns of one batch of
// logs. Channel cost ratios are resolved per channel, not per row, so a batch
// spanning a handful of channels issues a handful of lookups rather than one
// per log.
func backfillLogQuotaBatch(ctx context.Context, rows []backfillLogQuotaRow) (int, error) {
	fallbackByChannel := make(map[int]float64)
	updatesByRow := make(map[int]map[string]interface{}, len(rows))
	for _, row := range rows {
		other, _ := common.StrToMap(row.Other)
		updates := make(map[string]interface{}, 3)

		// Each column is filled only while it still holds its sentinel, so a
		// second run over the same rows writes nothing back.
		if row.BaseQuota == 0 {
			if baseQuota := consumeLogBaseQuota(row.Quota, other); baseQuota != 0 {
				updates["base_quota"] = baseQuota
			}
		}

		if row.ChannelCostRatio == 0 {
			scaled, estimated := backfillChannelCostRatio(other, row.ChannelId, fallbackByChannel)
			updates["channel_cost_ratio"] = scaled
			updates["channel_cost_ratio_estimated"] = estimated
		}

		if len(updates) > 0 {
			updatesByRow[row.Id] = updates
		}
	}

	if len(updatesByRow) == 0 {
		return 0, nil
	}
	updated := 0
	err := LOG_DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for id, updates := range updatesByRow {
			if err := tx.Table("logs").Where("id = ?", id).Updates(updates).Error; err != nil {
				return err
			}
			updated++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return updated, nil
}

// backfillChannelCostRatio resolves the snapshot pair for one historical log:
// the ratio its own billing record used, else the channel's current ratio
// flagged as an estimate.
func backfillChannelCostRatio(other map[string]interface{}, channelId int, fallbackByChannel map[int]float64) (int64, bool) {
	if ratio, ok := ParseSnapshotChannelCostRatio(other); ok {
		if scaled := EncodeChannelCostRatio(ratio); scaled != 0 {
			return scaled, false
		}
	}
	ratio, ok := fallbackByChannel[channelId]
	if !ok {
		ratio = currentChannelCostRatio(channelId)
		fallbackByChannel[channelId] = ratio
	}
	if scaled := EncodeChannelCostRatio(ratio); scaled != 0 {
		return scaled, true
	}
	return channelCostRatioScale, true
}

func ensureLogRequestId(log *Log) {
	if log != nil && log.RequestId == "" {
		log.RequestId = common.NewRequestId()
	}
}

func createLog(log *Log) error {
	ensureLogRequestId(log)
	return LOG_DB.Create(log).Error
}

func clickHouseLogOrder(prefix string) string {
	// Rows of one request can share a timestamp and request ID; the trailing
	// keys make offset paging deterministic for such ties.
	return prefix + "created_at desc, " + prefix + "request_id desc, " +
		prefix + "channel_id desc, " + prefix + "upstream_request_id desc, " + prefix + "other desc"
}

func assignDisplayLogIds(logs []*Log, startIdx int) {
	for i := range logs {
		logs[i].Id = startIdx + i + 1
	}
}

func formatUserLogs(logs []*Log, startIdx int) {
	for i := range logs {
		logs[i].ChannelName = ""
		var otherMap map[string]interface{}
		otherMap, _ = common.StrToMap(logs[i].Other)
		if otherMap != nil {
			// Remove admin-only debug fields.
			delete(otherMap, "admin_info")
			// Remove operation-audit details (operator/route info), admin-only.
			delete(otherMap, "audit_info")
			// Older logs stored the user-group override as a top-level field.
			// It is an internal billing factor, not a user-visible result. New
			// logs keep only group_ratio, which is the already-composed final ratio.
			for _, internalBillingField := range []string{
				"user_group_ratio",
				"base_group_ratio",
				"channel_ratio",
				"include_channel_ratio",
				"effective_ratio",
				"legacy_override",
				"billing_ratios",
			} {
				delete(otherMap, internalBillingField)
			}
			// delete(otherMap, "reject_reason")
			// delete(otherMap, "stream_status")
		}
		logs[i].Other = common.MapToJsonStr(otherMap)
	}
	assignDisplayLogIds(logs, startIdx)
}

// decodeLogRouteHistory reads the structured routing chain stored under
// Other.admin_info. Keeping this parsing in the model layer lets admin log
// views enrich older records, while formatUserLogs still removes the whole
// admin_info object for user-facing endpoints.
func decodeLogRouteHistory(other string) (map[string]interface{}, map[string]interface{}, []interface{}, bool) {
	if strings.TrimSpace(other) == "" {
		return nil, nil, nil, false
	}
	var otherMap map[string]interface{}
	if err := common.UnmarshalJsonStr(other, &otherMap); err != nil || otherMap == nil {
		return nil, nil, nil, false
	}
	adminInfo, ok := otherMap["admin_info"].(map[string]interface{})
	if !ok || adminInfo == nil {
		return otherMap, nil, nil, false
	}
	history, ok := adminInfo["route_history"].([]interface{})
	if !ok || len(history) == 0 {
		return otherMap, adminInfo, nil, false
	}
	return otherMap, adminInfo, history, true
}

func routeHistoryAttemptMap(value interface{}) (map[string]interface{}, bool) {
	attempt, ok := value.(map[string]interface{})
	return attempt, ok
}

func routeHistoryAttemptChannelID(value interface{}) (int, bool) {
	attempt, ok := routeHistoryAttemptMap(value)
	if !ok {
		return 0, false
	}
	idValue, ok := attempt["channel_id"].(float64)
	if !ok || idValue <= 0 || idValue != float64(int(idValue)) {
		return 0, false
	}
	channelID := int(idValue)
	if channelID <= 0 {
		return 0, false
	}
	return channelID, true
}

func collectRouteHistoryChannelIDs(logs []*Log, channelIds *types.Set[int]) {
	for _, log := range logs {
		_, _, history, ok := decodeLogRouteHistory(log.Other)
		if !ok {
			continue
		}
		for _, value := range history {
			if channelID, ok := routeHistoryAttemptChannelID(value); ok {
				channelIds.Add(channelID)
			}
		}
	}
}

func enrichRouteHistoryChannelNames(logs []*Log, channelMap map[int]string) {
	if len(channelMap) == 0 {
		return
	}
	for _, log := range logs {
		otherMap, adminInfo, history, ok := decodeLogRouteHistory(log.Other)
		if !ok {
			continue
		}
		changed := false
		for _, value := range history {
			attempt, ok := routeHistoryAttemptMap(value)
			if !ok {
				continue
			}
			channelID, ok := routeHistoryAttemptChannelID(value)
			if !ok {
				continue
			}
			if existingName, ok := attempt["channel_name"].(string); ok && strings.TrimSpace(existingName) != "" {
				continue
			}
			if channelName := strings.TrimSpace(channelMap[channelID]); channelName != "" {
				attempt["channel_name"] = channelName
				changed = true
			}
		}
		if changed {
			adminInfo["route_history"] = history
			otherMap["admin_info"] = adminInfo
			log.Other = common.MapToJsonStr(otherMap)
		}
	}
}

func GetLogByTokenId(tokenId int) (logs []*Log, err error) {
	order := "id desc"
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		order = clickHouseLogOrder("")
	}
	err = LOG_DB.Model(&Log{}).Where("token_id = ?", tokenId).Order(order).Limit(common.MaxRecentItems).Find(&logs).Error
	formatUserLogs(logs, 0)
	return logs, err
}

func RecordLog(userId int, logType int, content string) {
	if logType == LogTypeConsume && !common.LogConsumeEnabled {
		return
	}
	username, _ := GetUsernameById(userId, false)
	log := &Log{
		UserId:    userId,
		Username:  username,
		CreatedAt: common.GetTimestamp(),
		Type:      logType,
		Content:   content,
	}
	err := createLog(log)
	if err != nil {
		common.SysLog("failed to record log: " + err.Error())
	}
}

// RecordLogWithAdminInfo 记录操作日志，并将管理员相关信息存入 Other.admin_info，
func RecordLogWithAdminInfo(userId int, logType int, content string, adminInfo map[string]interface{}) {
	if logType == LogTypeConsume && !common.LogConsumeEnabled {
		return
	}
	username, _ := GetUsernameById(userId, false)
	log := &Log{
		UserId:    userId,
		Username:  username,
		CreatedAt: common.GetTimestamp(),
		Type:      logType,
		Content:   content,
	}
	if len(adminInfo) > 0 {
		other := map[string]interface{}{
			"admin_info": adminInfo,
		}
		log.Other = common.MapToJsonStr(other)
	}
	if err := createLog(log); err != nil {
		common.SysLog("failed to record log: " + err.Error())
	}
}

// buildOpField 构建语言无关的操作描述（写入 Other.op）。
// 前端依据 action(稳定操作标识) + params(结构化参数) 在渲染期用 i18n 本地化展示，
// 因此不在数据库中存储自然语言句子。
func buildOpField(action string, params map[string]interface{}) map[string]interface{} {
	op := map[string]interface{}{
		"action": action,
	}
	if len(params) > 0 {
		op["params"] = params
	}
	return op
}

// RecordLoginLog 记录用户登录成功的审计日志（type=LogTypeLogin）。
// username 由调用方传入（登录流程已持有用户对象），避免额外的数据库查询。
// content 为英文兜底文本（用于导出）；action+params 供前端本地化渲染。
// extra 可携带 login_method、user_agent 等附加信息（普通用户可见）。
func RecordLoginLog(userId int, username string, content string, ip string, action string, params map[string]interface{}, extra map[string]interface{}) {
	other := map[string]interface{}{}
	for k, v := range extra {
		other[k] = v
	}
	other["op"] = buildOpField(action, params)
	log := &Log{
		UserId:    userId,
		Username:  username,
		CreatedAt: common.GetTimestamp(),
		Type:      LogTypeLogin,
		Content:   content,
		Ip:        ip,
		Other:     common.MapToJsonStr(other),
	}
	if err := createLog(log); err != nil {
		common.SysLog("failed to record login log: " + err.Error())
	}
}

// RecordOperationAuditLog 记录管理/高危操作审计日志（type=LogTypeManage）。
// logUserId 为日志归属者，管理审计日志应归属实际操作者；目标资源/用户放入
// action params。username 内部按 logUserId 查询。content 为英文兜底文本（供导出使用）。
// action+params 写入 Other.op，供前端本地化渲染（普通用户可见，不含敏感信息）。
// adminInfo 存放操作者身份（写入 Other.admin_info，普通用户查询时剥离）；
// auditInfo 存放路由/方法/结果等中间件兜底信息（写入 Other.audit_info，普通用户查询时剥离）。
func RecordOperationAuditLog(logUserId int, content string, ip string, action string, params map[string]interface{}, adminInfo map[string]interface{}, auditInfo map[string]interface{}) {
	username, _ := GetUsernameById(logUserId, false)
	other := map[string]interface{}{
		"op": buildOpField(action, params),
	}
	if len(adminInfo) > 0 {
		other["admin_info"] = adminInfo
	}
	if len(auditInfo) > 0 {
		other["audit_info"] = auditInfo
	}
	log := &Log{
		UserId:    logUserId,
		Username:  username,
		CreatedAt: common.GetTimestamp(),
		Type:      LogTypeManage,
		Content:   content,
		Ip:        ip,
		Other:     common.MapToJsonStr(other),
	}
	if err := createLog(log); err != nil {
		common.SysLog("failed to record operation audit log: " + err.Error())
	}
}

func RecordTopupLog(userId int, content string, callerIp string, paymentMethod string, callbackPaymentMethod string) {
	username, _ := GetUsernameById(userId, false)
	adminInfo := map[string]interface{}{
		"server_ip":               common.GetIp(),
		"node_name":               common.NodeName,
		"caller_ip":               callerIp,
		"payment_method":          paymentMethod,
		"callback_payment_method": callbackPaymentMethod,
		"version":                 common.Version,
	}
	other := map[string]interface{}{
		"admin_info": adminInfo,
	}
	log := &Log{
		UserId:    userId,
		Username:  username,
		CreatedAt: common.GetTimestamp(),
		Type:      LogTypeTopup,
		Content:   content,
		Ip:        callerIp,
		Other:     common.MapToJsonStr(other),
	}
	err := createLog(log)
	if err != nil {
		common.SysLog("failed to record topup log: " + err.Error())
	}
}

func RecordErrorLog(c *gin.Context, userId int, channelId int, modelName string, tokenName string, content string, tokenId int, useTimeSeconds int,
	isStream bool, group string, other map[string]interface{}) {
	logger.LogInfo(c, fmt.Sprintf("record error log: userId=%d, channelId=%d, modelName=%s, tokenName=%s, content=%s", userId, channelId, modelName, tokenName, common.LocalLogPreview(content)))
	username := c.GetString("username")
	requestId := c.GetString(common.RequestIdKey)
	upstreamRequestId := c.GetString(common.UpstreamRequestIdKey)
	otherStr := common.MapToJsonStr(other)
	// 判断是否需要记录 IP
	needRecordIp := false
	if settingMap, err := GetUserSetting(userId, false); err == nil {
		if settingMap.RecordIpLog {
			needRecordIp = true
		}
	}
	log := &Log{
		UserId:           userId,
		Username:         username,
		CreatedAt:        common.GetTimestamp(),
		Type:             LogTypeError,
		Content:          content,
		PromptTokens:     0,
		CompletionTokens: 0,
		TokenName:        tokenName,
		ModelName:        modelName,
		Quota:            0,
		ChannelId:        channelId,
		TokenId:          tokenId,
		UseTime:          useTimeSeconds,
		IsStream:         isStream,
		Group:            group,
		Ip: func() string {
			if needRecordIp {
				return c.ClientIP()
			}
			return ""
		}(),
		RequestId:         requestId,
		UpstreamRequestId: upstreamRequestId,
		Other:             otherStr,
	}
	err := createLog(log)
	if err != nil {
		logger.LogError(c, "failed to record log: "+err.Error())
	}
}

type RecordConsumeLogParams struct {
	ChannelId        int                    `json:"channel_id"`
	PromptTokens     int                    `json:"prompt_tokens"`
	CompletionTokens int                    `json:"completion_tokens"`
	ModelName        string                 `json:"model_name"`
	TokenName        string                 `json:"token_name"`
	Quota            int                    `json:"quota"`
	Content          string                 `json:"content"`
	TokenId          int                    `json:"token_id"`
	UseTimeSeconds   int                    `json:"use_time_seconds"`
	IsStream         bool                   `json:"is_stream"`
	Group            string                 `json:"group"`
	Other            map[string]interface{} `json:"other"`
}

func RecordConsumeLog(c *gin.Context, userId int, params RecordConsumeLogParams) {
	if !common.LogConsumeEnabled {
		return
	}
	logger.LogInfo(c, fmt.Sprintf("record consume log: userId=%d, params=%s", userId, common.GetJsonString(params)))
	username := c.GetString("username")
	requestId := c.GetString(common.RequestIdKey)
	upstreamRequestId := c.GetString(common.UpstreamRequestIdKey)
	createdAt := common.GetTimestamp()
	otherStr := common.MapToJsonStr(params.Other)
	// 判断是否需要记录 IP
	needRecordIp := false
	if settingMap, err := GetUserSetting(userId, false); err == nil {
		if settingMap.RecordIpLog {
			needRecordIp = true
		}
	}
	log := &Log{
		UserId:           userId,
		Username:         username,
		CreatedAt:        createdAt,
		Type:             LogTypeConsume,
		Content:          params.Content,
		PromptTokens:     params.PromptTokens,
		CompletionTokens: params.CompletionTokens,
		TokenName:        params.TokenName,
		ModelName:        params.ModelName,
		Quota:            params.Quota,
		BaseQuota:        consumeLogBaseQuota(params.Quota, params.Other),
		ChannelId:        params.ChannelId,
		TokenId:          params.TokenId,
		UseTime:          params.UseTimeSeconds,
		IsStream:         params.IsStream,
		Group:            params.Group,
		Ip: func() string {
			if needRecordIp {
				return c.ClientIP()
			}
			return ""
		}(),
		RequestId:         requestId,
		UpstreamRequestId: upstreamRequestId,
		Other:             otherStr,
	}
	// Freeze the channel cost ratio this request ran at. The cost total is
	// rebuilt from these snapshots, so an operator editing a channel's cost
	// ratio must not reprice the requests already settled above.
	log.ChannelCostRatio, log.ChannelCostRatioEstimated = ResolveLogChannelCostRatio(c, params.ChannelId, params.Other)
	err := createLog(log)
	if err != nil {
		logger.LogError(c, "failed to record log: "+err.Error())
	}
	if common.DataExportEnabled {
		LogQuotaData(QuotaDataLogParams{
			UserID:    userId,
			Username:  username,
			ModelName: params.ModelName,
			Quota:     params.Quota,
			CreatedAt: createdAt,
			TokenUsed: params.PromptTokens + params.CompletionTokens,
			UseGroup:  params.Group,
			TokenID:   params.TokenId,
			ChannelID: params.ChannelId,
			NodeName:  common.NodeName,
		})
	}
}

type RecordTaskBillingLogParams struct {
	UserId    int
	LogType   int
	Content   string
	ChannelId int
	ModelName string
	Quota     int
	TokenId   int
	Group     string
	Other     map[string]interface{}
	NodeName  string // 任务发起节点；为空时回退当前节点
	RequestId string // 提交请求的 x-oneapi-request-id；为空时自动生成
}

func RecordTaskBillingLog(params RecordTaskBillingLogParams) {
	if params.LogType == LogTypeConsume && !common.LogConsumeEnabled {
		return
	}
	username, _ := GetUsernameById(params.UserId, false)
	tokenName := ""
	if params.TokenId > 0 {
		if token, err := GetTokenById(params.TokenId); err == nil {
			tokenName = token.Name
		}
	}
	createdAt := common.GetTimestamp()
	log := &Log{
		UserId:    params.UserId,
		Username:  username,
		CreatedAt: createdAt,
		Type:      params.LogType,
		Content:   params.Content,
		TokenName: tokenName,
		ModelName: params.ModelName,
		Quota:     params.Quota,
		ChannelId: params.ChannelId,
		TokenId:   params.TokenId,
		Group:     params.Group,
		Other:     common.MapToJsonStr(params.Other),
		RequestId: params.RequestId,
	}
	if params.LogType == LogTypeConsume {
		log.BaseQuota = consumeLogBaseQuota(params.Quota, params.Other)
		// Task billing runs off the request path often enough to have no gin
		// context, so the snapshot resolves from the log's own billing record
		// and, failing that, the channel row.
		log.ChannelCostRatio, log.ChannelCostRatioEstimated = ResolveTaskLogChannelCostRatio(params.Other, params.ChannelId)
	}
	err := createLog(log)
	if err != nil {
		common.SysLog("failed to record task billing log: " + err.Error())
	}
	if params.LogType == LogTypeConsume && common.DataExportEnabled {
		nodeName := params.NodeName
		if nodeName == "" {
			nodeName = common.NodeName
		}
		LogQuotaData(QuotaDataLogParams{
			UserID:    params.UserId,
			Username:  username,
			ModelName: params.ModelName,
			Quota:     params.Quota,
			CreatedAt: createdAt,
			UseGroup:  params.Group,
			TokenID:   params.TokenId,
			ChannelID: params.ChannelId,
			NodeName:  nodeName,
		})
	}
}

func GetAllLogs(logType int, startTimestamp int64, endTimestamp int64, modelName string, username string, tokenName string, startIdx int, num int, channel int, group string, requestId string, upstreamRequestId string) (logs []*Log, total int64, err error) {
	var tx *gorm.DB
	if logType == LogTypeUnknown {
		tx = LOG_DB
	} else {
		tx = LOG_DB.Where("logs.type = ?", logType)
	}

	if tx, err = applyExplicitLogTextFilter(tx, "logs.model_name", modelName); err != nil {
		return nil, 0, err
	}
	if tx, err = applyExplicitLogTextFilter(tx, "logs.username", username); err != nil {
		return nil, 0, err
	}
	if tokenName != "" {
		tx = tx.Where("logs.token_name = ?", tokenName)
	}
	if requestId != "" {
		tx = tx.Where("logs.request_id = ?", requestId)
	}
	if upstreamRequestId != "" {
		tx = tx.Where("logs.upstream_request_id = ?", upstreamRequestId)
	}
	if startTimestamp != 0 {
		tx = tx.Where("logs.created_at >= ?", startTimestamp)
	}
	if endTimestamp != 0 {
		tx = tx.Where("logs.created_at <= ?", endTimestamp)
	}
	if channel != 0 {
		tx = tx.Where("logs.channel_id = ?", channel)
	}
	if group != "" {
		tx = tx.Where("logs."+logGroupCol+" = ?", group)
	}
	err = tx.Model(&Log{}).Count(&total).Error
	if err != nil {
		return nil, 0, err
	}
	order := "logs.created_at desc, logs.id desc"
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		order = clickHouseLogOrder("logs.")
	}
	err = tx.Order(order).Limit(num).Offset(startIdx).Find(&logs).Error
	if err != nil {
		return nil, 0, err
	}
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		assignDisplayLogIds(logs, startIdx)
	}

	channelIds := types.NewSet[int]()
	for _, log := range logs {
		if log.ChannelId != 0 {
			channelIds.Add(log.ChannelId)
		}
	}
	collectRouteHistoryChannelIDs(logs, channelIds)

	if channelIds.Len() > 0 {
		var channels []struct {
			Id   int    `gorm:"column:id"`
			Name string `gorm:"column:name"`
		}
		if common.MemoryCacheEnabled {
			// Cache get channel
			for _, channelId := range channelIds.Items() {
				if cacheChannel, err := CacheGetChannel(channelId); err == nil {
					channels = append(channels, struct {
						Id   int    `gorm:"column:id"`
						Name string `gorm:"column:name"`
					}{
						Id:   channelId,
						Name: cacheChannel.Name,
					})
				}
			}
		} else {
			// Bulk query channels from DB
			if err = DB.Table("channels").Select("id, name").Where("id IN ?", channelIds.Items()).Find(&channels).Error; err != nil {
				return logs, total, err
			}
		}
		channelMap := make(map[int]string, len(channels))
		for _, channel := range channels {
			channelMap[channel.Id] = channel.Name
		}
		for i := range logs {
			logs[i].ChannelName = channelMap[logs[i].ChannelId]
		}
		enrichRouteHistoryChannelNames(logs, channelMap)
	}

	return logs, total, err
}

const logSearchCountLimit = 10000

func GetUserLogs(userId int, logType int, startTimestamp int64, endTimestamp int64, modelName string, tokenName string, startIdx int, num int, group string, requestId string, upstreamRequestId string) (logs []*Log, total int64, err error) {
	var tx *gorm.DB
	if logType == LogTypeUnknown {
		tx = LOG_DB.Where("logs.user_id = ?", userId)
	} else {
		tx = LOG_DB.Where("logs.user_id = ? and logs.type = ?", userId, logType)
	}

	if tx, err = applyExplicitLogTextFilter(tx, "logs.model_name", modelName); err != nil {
		return nil, 0, err
	}
	if tokenName != "" {
		tx = tx.Where("logs.token_name = ?", tokenName)
	}
	if requestId != "" {
		tx = tx.Where("logs.request_id = ?", requestId)
	}
	if upstreamRequestId != "" {
		tx = tx.Where("logs.upstream_request_id = ?", upstreamRequestId)
	}
	if startTimestamp != 0 {
		tx = tx.Where("logs.created_at >= ?", startTimestamp)
	}
	if endTimestamp != 0 {
		tx = tx.Where("logs.created_at <= ?", endTimestamp)
	}
	if group != "" {
		tx = tx.Where("logs."+logGroupCol+" = ?", group)
	}
	err = tx.Model(&Log{}).Limit(logSearchCountLimit).Count(&total).Error
	if err != nil {
		common.SysError("failed to count user logs: " + err.Error())
		return nil, 0, errors.New("查询日志失败")
	}
	order := "logs.id desc"
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		order = clickHouseLogOrder("logs.")
	}
	err = tx.Order(order).Limit(num).Offset(startIdx).Find(&logs).Error
	if err != nil {
		common.SysError("failed to search user logs: " + err.Error())
		return nil, 0, errors.New("查询日志失败")
	}

	formatUserLogs(logs, startIdx)
	return logs, total, err
}

type Stat struct {
	Quota int `json:"quota"`
	Rpm   int `json:"rpm"`
	Tpm   int `json:"tpm"`
}

func SumUsedQuota(logType int, startTimestamp int64, endTimestamp int64, modelName string, username string, tokenName string, channel int, group string) (stat Stat, err error) {
	tx := LOG_DB.Table("logs").Select("COALESCE(sum(quota), 0) quota")

	// 为rpm和tpm创建单独的查询
	rpmTpmQuery := LOG_DB.Table("logs").Select("count(*) rpm, COALESCE(sum(prompt_tokens), 0) + COALESCE(sum(completion_tokens), 0) tpm")

	if tx, err = applyExplicitLogTextFilter(tx, "username", username); err != nil {
		return stat, err
	}
	if rpmTpmQuery, err = applyExplicitLogTextFilter(rpmTpmQuery, "username", username); err != nil {
		return stat, err
	}
	if tokenName != "" {
		tx = tx.Where("token_name = ?", tokenName)
		rpmTpmQuery = rpmTpmQuery.Where("token_name = ?", tokenName)
	}
	if startTimestamp != 0 {
		tx = tx.Where("created_at >= ?", startTimestamp)
	}
	if endTimestamp != 0 {
		tx = tx.Where("created_at <= ?", endTimestamp)
	}
	if tx, err = applyExplicitLogTextFilter(tx, "model_name", modelName); err != nil {
		return stat, err
	}
	if rpmTpmQuery, err = applyExplicitLogTextFilter(rpmTpmQuery, "model_name", modelName); err != nil {
		return stat, err
	}
	if channel != 0 {
		tx = tx.Where("channel_id = ?", channel)
		rpmTpmQuery = rpmTpmQuery.Where("channel_id = ?", channel)
	}
	if group != "" {
		tx = tx.Where(logGroupCol+" = ?", group)
		rpmTpmQuery = rpmTpmQuery.Where(logGroupCol+" = ?", group)
	}

	tx = tx.Where("type = ?", LogTypeConsume)
	rpmTpmQuery = rpmTpmQuery.Where("type = ?", LogTypeConsume)

	// 只统计最近60秒的rpm和tpm
	rpmTpmQuery = rpmTpmQuery.Where("created_at >= ?", time.Now().Add(-60*time.Second).Unix())

	// 执行查询
	if err := tx.Scan(&stat).Error; err != nil {
		common.SysError("failed to query log stat: " + err.Error())
		return stat, errors.New("查询统计数据失败")
	}
	if err := rpmTpmQuery.Scan(&stat).Error; err != nil {
		common.SysError("failed to query rpm/tpm stat: " + err.Error())
		return stat, errors.New("查询统计数据失败")
	}

	return stat, nil
}

func SumUsedToken(logType int, startTimestamp int64, endTimestamp int64, modelName string, username string, tokenName string) (token int) {
	tx := LOG_DB.Table("logs").Select("COALESCE(sum(prompt_tokens), 0) + COALESCE(sum(completion_tokens), 0)")
	if username != "" {
		tx = tx.Where("username = ?", username)
	}
	if tokenName != "" {
		tx = tx.Where("token_name = ?", tokenName)
	}
	if startTimestamp != 0 {
		tx = tx.Where("created_at >= ?", startTimestamp)
	}
	if endTimestamp != 0 {
		tx = tx.Where("created_at <= ?", endTimestamp)
	}
	if modelName != "" {
		tx = tx.Where("model_name = ?", modelName)
	}
	tx.Where("type = ?", LogTypeConsume).Scan(&token)
	return token
}

func CountOldLog(ctx context.Context, targetTimestamp int64) (int64, error) {
	var total int64
	if err := LOG_DB.WithContext(ctx).Model(&Log{}).Where("created_at < ?", targetTimestamp).Count(&total).Error; err != nil {
		return 0, err
	}
	return total, nil
}

func DeleteOldLogBatch(ctx context.Context, targetTimestamp int64, limit int) (int64, error) {
	if limit <= 0 {
		limit = 100
	}
	if nil != ctx.Err() {
		return 0, ctx.Err()
	}

	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		// ClickHouse DELETE is a heavy mutation that rewrites data parts, so
		// per-batch mutations would be pathologically slow. Remove all matching
		// rows in a single synchronous mutation regardless of limit; the reported
		// count lets the caller's progress loop complete in one pass.
		total, err := CountOldLog(ctx, targetTimestamp)
		if err != nil {
			return 0, err
		}
		if total == 0 {
			return 0, nil
		}
		if err := LOG_DB.WithContext(ctx).Exec(
			"ALTER TABLE logs DELETE WHERE created_at < ? SETTINGS mutations_sync = 1",
			targetTimestamp,
		).Error; err != nil {
			return 0, err
		}
		return total, nil
	}

	result := LOG_DB.WithContext(ctx).Where("created_at < ?", targetTimestamp).Limit(limit).Delete(&Log{})
	if nil != result.Error {
		return 0, result.Error
	}
	return result.RowsAffected, nil
}
