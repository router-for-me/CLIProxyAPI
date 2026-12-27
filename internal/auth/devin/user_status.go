package devin

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protowire"
)

const (
	// DevinGetUserStatusPath is the Connect-RPC unary endpoint for seat management and quota.
	DevinGetUserStatusPath = "/exa.seat_management_pb.SeatManagementService/GetUserStatus"

	devinFingerprintHexLen = 732
)

// DevinUserStatus contains plan, quota, and account metadata returned by GetUserStatus.
type DevinUserStatus struct {
	Email                       string    `json:"email,omitempty"`
	UserName                    string    `json:"user_name,omitempty"`
	UserID                      string    `json:"user_id,omitempty"`
	TeamID                      string    `json:"team_id,omitempty"`
	OrgID                       string    `json:"org_id,omitempty"`
	OrgName                     string    `json:"org_name,omitempty"`
	Plan                        string    `json:"plan,omitempty"`
	DailyQuotaRemainingPercent  int64     `json:"daily_quota_remaining_percent"`
	WeeklyQuotaRemainingPercent int64     `json:"weekly_quota_remaining_percent"`
	DailyQuotaResetAt           time.Time `json:"daily_quota_reset_at,omitempty"`
	WeeklyQuotaResetAt          time.Time `json:"weekly_quota_reset_at,omitempty"`
	ACUConsumed                 float64   `json:"acu_consumed,omitempty"`
	ACULimit                    float64   `json:"acu_limit,omitempty"`
	PrimaryACULimit             float64   `json:"primary_acu_limit,omitempty"`
	DollarsConsumed             float64   `json:"dollars_consumed,omitempty"`
	DollarsLimit                float64   `json:"dollars_limit,omitempty"`
	PrimaryDollarsLimit         float64   `json:"primary_dollars_limit,omitempty"`
	PlanStart                   time.Time `json:"plan_start,omitempty"`
	PlanEnd                     time.Time `json:"plan_end,omitempty"`

	hasDailyQuota          bool
	hasWeeklyQuota         bool
	invalidACUConsumed     bool
	invalidDollarsConsumed bool
}

// EffectiveACULimit returns the positive plan-period ACU cap, falling back to
// PrimaryACULimit when ACULimit is unset or non-positive.
func (s *DevinUserStatus) EffectiveACULimit() float64 {
	if s == nil {
		return 0
	}
	if !math.IsNaN(s.ACULimit) && !math.IsInf(s.ACULimit, 0) && s.ACULimit > 0 {
		return s.ACULimit
	}
	if !math.IsNaN(s.PrimaryACULimit) && !math.IsInf(s.PrimaryACULimit, 0) && s.PrimaryACULimit > 0 {
		return s.PrimaryACULimit
	}
	return 0
}

// HasACU reports whether the status carries ACU-billed usage or a positive ACU cap.
func (s *DevinUserStatus) HasACU() bool {
	if s == nil {
		return false
	}
	if s.EffectiveACULimit() > 0 {
		return true
	}
	return !math.IsNaN(s.ACUConsumed) && !math.IsInf(s.ACUConsumed, 0) && s.ACUConsumed > 0
}

// EffectiveDollarsLimit returns the positive plan-period dollar cap, falling
// back to PrimaryDollarsLimit when DollarsLimit is unset or non-positive.
func (s *DevinUserStatus) EffectiveDollarsLimit() float64 {
	if s == nil {
		return 0
	}
	if !math.IsNaN(s.DollarsLimit) && !math.IsInf(s.DollarsLimit, 0) && s.DollarsLimit > 0 {
		return s.DollarsLimit
	}
	if !math.IsNaN(s.PrimaryDollarsLimit) && !math.IsInf(s.PrimaryDollarsLimit, 0) && s.PrimaryDollarsLimit > 0 {
		return s.PrimaryDollarsLimit
	}
	return 0
}

// HasDollars reports whether the status carries dollar-denominated enterprise
// usage or a positive dollar cap.
func (s *DevinUserStatus) HasDollars() bool {
	if s == nil {
		return false
	}
	if s.EffectiveDollarsLimit() > 0 {
		return true
	}
	return !math.IsNaN(s.DollarsConsumed) && !math.IsInf(s.DollarsConsumed, 0) && s.DollarsConsumed > 0
}

func formatDevinQuotaFloat(v float64) string {
	rounded := math.Round(v*1e6) / 1e6
	if rounded == 0 {
		rounded = 0
	}
	return strconv.FormatFloat(rounded, 'f', -1, 64)
}

func applyUsageBudgetSignals(signals map[string]string, prefix string, active bool, rawUsed float64, invalidUsed bool, limit float64) {
	consumedKey := prefix + "_consumed"
	limitKey := prefix + "_limit"
	remainingKey := prefix + "_remaining"
	percentKey := prefix + "_remaining_percent"
	if !active {
		delete(signals, consumedKey)
		delete(signals, limitKey)
		delete(signals, remainingKey)
		delete(signals, percentKey)
		return
	}
	if invalidUsed || math.IsNaN(rawUsed) || math.IsInf(rawUsed, 0) || rawUsed < 0 {
		delete(signals, consumedKey)
		delete(signals, remainingKey)
		delete(signals, percentKey)
		if limit > 0 {
			signals[limitKey] = formatDevinQuotaFloat(limit)
		} else {
			delete(signals, limitKey)
		}
		return
	}
	used := rawUsed
	signals[consumedKey] = formatDevinQuotaFloat(used)
	if limit > 0 {
		remaining := limit - used
		if remaining < 0 {
			remaining = 0
		}
		remainingPct := int64(math.Round((remaining / limit) * 100))
		if remainingPct < 0 {
			remainingPct = 0
		} else if remainingPct > 100 {
			remainingPct = 100
		}
		signals[limitKey] = formatDevinQuotaFloat(limit)
		signals[remainingKey] = formatDevinQuotaFloat(remaining)
		signals[percentKey] = fmt.Sprintf("%d%%", remainingPct)
		return
	}
	delete(signals, limitKey)
	delete(signals, remainingKey)
	delete(signals, percentKey)
}

// ApplyQuotaSignals writes observed Devin plan, daily/weekly quota, ACU, and
// dollar balance signals into the target map, clearing stale signals from
// billing models that do not apply to the account.
func (s *DevinUserStatus) ApplyQuotaSignals(signals map[string]string) {
	if s == nil || signals == nil {
		return
	}
	if s.Plan != "" {
		signals["plan"] = s.Plan
	}

	hasACU := s.HasACU()
	hasDollars := s.HasDollars()
	hasUsageBudget := hasACU || hasDollars
	hasDailyWeekly := s.hasDailyQuota || s.hasWeeklyQuota ||
		s.DailyQuotaRemainingPercent > 0 || s.WeeklyQuotaRemainingPercent > 0 ||
		!s.DailyQuotaResetAt.IsZero() || !s.WeeklyQuotaResetAt.IsZero()

	if !hasUsageBudget || hasDailyWeekly {
		signals["daily_quota_remaining_percent"] = fmt.Sprintf("%d%%", s.DailyQuotaRemainingPercent)
		signals["weekly_quota_remaining_percent"] = fmt.Sprintf("%d%%", s.WeeklyQuotaRemainingPercent)
		if !s.DailyQuotaResetAt.IsZero() {
			signals["daily_quota_reset_at"] = s.DailyQuotaResetAt.Format(time.RFC3339)
		}
		if !s.WeeklyQuotaResetAt.IsZero() {
			signals["weekly_quota_reset_at"] = s.WeeklyQuotaResetAt.Format(time.RFC3339)
		}
	} else {
		delete(signals, "daily_quota_remaining_percent")
		delete(signals, "weekly_quota_remaining_percent")
		delete(signals, "daily_quota_reset_at")
		delete(signals, "weekly_quota_reset_at")
	}

	applyUsageBudgetSignals(signals, "acu", hasACU, s.ACUConsumed, s.invalidACUConsumed, s.EffectiveACULimit())
	applyUsageBudgetSignals(signals, "dollars", hasDollars, s.DollarsConsumed, s.invalidDollarsConsumed, s.EffectiveDollarsLimit())

	if !s.PlanStart.IsZero() {
		signals["plan_start"] = s.PlanStart.Format(time.RFC3339)
	}
	if !s.PlanEnd.IsZero() {
		signals["plan_end"] = s.PlanEnd.Format(time.RFC3339)
	}
}

// GenerateDeviceFingerprint generates a 732-character hex device fingerprint.
// When seed is empty, it generates a cryptographically random 732-character hex string per request.
// When seed is provided, it derives a deterministic 732-character hex fingerprint.
func GenerateDeviceFingerprint(seed string) string {
	if seed == "" {
		var b [devinFingerprintHexLen / 2]byte
		if _, err := rand.Read(b[:]); err == nil {
			return hex.EncodeToString(b[:])
		}
		seed = uuid.New().String()
	}
	var sb strings.Builder
	counter := 0
	for sb.Len() < devinFingerprintHexLen {
		h := sha256.Sum256([]byte(fmt.Sprintf("%s-%d", seed, counter)))
		sb.WriteString(hex.EncodeToString(h[:]))
		counter++
	}
	return sb.String()[:devinFingerprintHexLen]
}

// BuildGetUserStatusRequest serializes a Connect-RPC GetUserStatus request protobuf.
func BuildGetUserStatusRequest(sessionToken, deviceFingerprint string) []byte {
	if deviceFingerprint == "" {
		deviceFingerprint = GenerateDeviceFingerprint(sessionToken)
	}

	var f1Bytes []byte
	f1Bytes = protowire.AppendTag(f1Bytes, 1, protowire.BytesType)
	f1Bytes = protowire.AppendString(f1Bytes, "chisel")

	f1Bytes = protowire.AppendTag(f1Bytes, 2, protowire.BytesType)
	f1Bytes = protowire.AppendString(f1Bytes, "3000.10.21")

	f1Bytes = protowire.AppendTag(f1Bytes, 3, protowire.BytesType)
	f1Bytes = protowire.AppendString(f1Bytes, sessionToken)

	f1Bytes = protowire.AppendTag(f1Bytes, 4, protowire.BytesType)
	f1Bytes = protowire.AppendString(f1Bytes, "en")

	f1Bytes = protowire.AppendTag(f1Bytes, 5, protowire.BytesType)
	f1Bytes = protowire.AppendString(f1Bytes, runtime.GOOS)

	f1Bytes = protowire.AppendTag(f1Bytes, 7, protowire.BytesType)
	f1Bytes = protowire.AppendString(f1Bytes, "3000.10.21")

	f1Bytes = protowire.AppendTag(f1Bytes, 12, protowire.BytesType)
	f1Bytes = protowire.AppendString(f1Bytes, "chisel")

	f1Bytes = protowire.AppendTag(f1Bytes, 31, protowire.BytesType)
	f1Bytes = protowire.AppendString(f1Bytes, deviceFingerprint)

	var reqBytes []byte
	reqBytes = protowire.AppendTag(reqBytes, 1, protowire.BytesType)
	reqBytes = protowire.AppendBytes(reqBytes, f1Bytes)

	return reqBytes
}

// ParseGetUserStatusResponse decodes the binary protobuf returned by GetUserStatus.
func ParseGetUserStatusResponse(data []byte) (*DevinUserStatus, error) {
	if len(data) == 0 {
		return nil, errors.New("empty response data")
	}

	status := &DevinUserStatus{}
	var topPlan, nestedPlan devinPlanInfo
	rem := data
	for len(rem) > 0 {
		num, wireType, n := protowire.ConsumeTag(rem)
		if n <= 0 {
			return nil, protowire.ParseError(n)
		}
		rem = rem[n:]

		if num == 1 && wireType == protowire.BytesType {
			// Field 1: user_status
			userStatusBytes, m := protowire.ConsumeBytes(rem)
			if m <= 0 {
				return nil, protowire.ParseError(m)
			}
			rem = rem[m:]

			parseUserStatus(userStatusBytes, status, &nestedPlan)
		} else if num == 2 && wireType == protowire.BytesType {
			// Field 2: plan_info (authoritative copy; nested plan_status.plan_info fills omitted devin_info)
			planInfoBytes, m := protowire.ConsumeBytes(rem)
			if m <= 0 {
				return nil, protowire.ParseError(m)
			}
			rem = rem[m:]

			parsePlanInfo(planInfoBytes, &topPlan)
		} else {
			m := protowire.ConsumeFieldValue(num, wireType, rem)
			if m <= 0 {
				return nil, protowire.ParseError(m)
			}
			rem = rem[m:]
		}
	}

	status.Plan = topPlan.plan
	if status.Plan == "" {
		status.Plan = nestedPlan.plan
	}
	status.OrgID = topPlan.orgID
	if status.OrgID == "" {
		status.OrgID = nestedPlan.orgID
	}
	status.OrgName = topPlan.orgName
	if status.OrgName == "" {
		status.OrgName = nestedPlan.orgName
	}

	return status, nil
}

type devinPlanInfo struct {
	plan    string
	orgID   string
	orgName string
}

func parseUserStatus(data []byte, status *DevinUserStatus, nestedPlan *devinPlanInfo) {
	rem := data
	for len(rem) > 0 {
		num, wireType, n := protowire.ConsumeTag(rem)
		if n <= 0 {
			return
		}
		rem = rem[n:]

		if wireType == protowire.BytesType {
			bytesVal, m := protowire.ConsumeBytes(rem)
			if m <= 0 {
				return
			}
			rem = rem[m:]

			switch num {
			case 3:
				status.UserName = string(bytesVal)
			case 5:
				status.TeamID = string(bytesVal)
			case 7:
				status.Email = string(bytesVal)
			case 13:
				parsePlanStatus(bytesVal, status, nestedPlan)
			case 36:
				status.UserID = string(bytesVal)
			}
		} else {
			m := protowire.ConsumeFieldValue(num, wireType, rem)
			if m <= 0 {
				return
			}
			rem = rem[m:]
		}
	}
}

func parsePlanStatus(data []byte, status *DevinUserStatus, nestedPlan *devinPlanInfo) {
	rem := data
	for len(rem) > 0 {
		num, wireType, n := protowire.ConsumeTag(rem)
		if n <= 0 {
			return
		}
		rem = rem[n:]

		switch wireType {
		case protowire.BytesType:
			bytesVal, m := protowire.ConsumeBytes(rem)
			if m <= 0 {
				return
			}
			rem = rem[m:]

			switch num {
			case 1:
				parsePlanInfo(bytesVal, nestedPlan)
			case 2:
				sec := parseSecondsSubfield(bytesVal)
				if sec > 0 {
					status.PlanStart = time.Unix(sec, 0).UTC()
				}
			case 3:
				sec := parseSecondsSubfield(bytesVal)
				if sec > 0 {
					status.PlanEnd = time.Unix(sec, 0).UTC()
				}
			}

		case protowire.VarintType:
			val, m := protowire.ConsumeVarint(rem)
			if m <= 0 {
				return
			}
			rem = rem[m:]

			switch num {
			case 14:
				status.DailyQuotaRemainingPercent = int64(val)
				status.hasDailyQuota = true
			case 15:
				status.WeeklyQuotaRemainingPercent = int64(val)
				status.hasWeeklyQuota = true
			case 17:
				if val > 0 {
					status.DailyQuotaResetAt = time.Unix(int64(val), 0).UTC()
				}
			case 18:
				if val > 0 {
					status.WeeklyQuotaResetAt = time.Unix(int64(val), 0).UTC()
				}
			}

		case protowire.Fixed64Type:
			val, m := protowire.ConsumeFixed64(rem)
			if m <= 0 {
				return
			}
			rem = rem[m:]

			f := math.Float64frombits(val)
			nonFinite := math.IsNaN(f) || math.IsInf(f, 0)
			switch num {
			case 19:
				if nonFinite || f < 0 {
					status.ACUConsumed = 0
					status.invalidACUConsumed = true
				} else {
					status.ACUConsumed = f
					status.invalidACUConsumed = false
				}
			case 20:
				if nonFinite {
					status.ACULimit = 0
				} else {
					status.ACULimit = f
				}
			case 21:
				if nonFinite || f < 0 {
					status.DollarsConsumed = 0
					status.invalidDollarsConsumed = true
				} else {
					status.DollarsConsumed = f
					status.invalidDollarsConsumed = false
				}
			case 22:
				if nonFinite {
					status.DollarsLimit = 0
				} else {
					status.DollarsLimit = f
				}
			case 23:
				if nonFinite {
					status.PrimaryACULimit = 0
				} else {
					status.PrimaryACULimit = f
				}
			case 24:
				if nonFinite {
					status.PrimaryDollarsLimit = 0
				} else {
					status.PrimaryDollarsLimit = f
				}
			}

		default:
			m := protowire.ConsumeFieldValue(num, wireType, rem)
			if m <= 0 {
				return
			}
			rem = rem[m:]
		}
	}
}

func parsePlanInfo(data []byte, info *devinPlanInfo) {
	rem := data
	for len(rem) > 0 {
		num, wireType, n := protowire.ConsumeTag(rem)
		if n <= 0 {
			return
		}
		rem = rem[n:]

		if wireType == protowire.BytesType {
			bytesVal, m := protowire.ConsumeBytes(rem)
			if m <= 0 {
				return
			}
			rem = rem[m:]

			switch num {
			case 2:
				if v := strings.TrimSpace(string(bytesVal)); v != "" {
					info.plan = v
				}
			case 33:
				parsePlanInfoOrg(bytesVal, info)
			}
		} else {
			m := protowire.ConsumeFieldValue(num, wireType, rem)
			if m <= 0 {
				return
			}
			rem = rem[m:]
		}
	}
}

func parsePlanInfoOrg(data []byte, info *devinPlanInfo) {
	rem := data
	for len(rem) > 0 {
		num, wireType, n := protowire.ConsumeTag(rem)
		if n <= 0 {
			return
		}
		rem = rem[n:]

		if wireType == protowire.BytesType {
			bytesVal, m := protowire.ConsumeBytes(rem)
			if m <= 0 {
				return
			}
			rem = rem[m:]

			switch num {
			case 4:
				if v := strings.TrimSpace(string(bytesVal)); v != "" {
					info.orgID = v
				}
			case 8:
				if v := strings.TrimSpace(string(bytesVal)); v != "" {
					info.orgName = v
				}
			}
		} else {
			m := protowire.ConsumeFieldValue(num, wireType, rem)
			if m <= 0 {
				return
			}
			rem = rem[m:]
		}
	}
}

func parseSecondsSubfield(data []byte) int64 {
	rem := data
	for len(rem) > 0 {
		num, wireType, n := protowire.ConsumeTag(rem)
		if n <= 0 {
			return 0
		}
		rem = rem[n:]

		if wireType == protowire.VarintType {
			val, m := protowire.ConsumeVarint(rem)
			if m <= 0 {
				return 0
			}
			rem = rem[m:]
			if num == 1 {
				return int64(val)
			}
		} else {
			m := protowire.ConsumeFieldValue(num, wireType, rem)
			if m <= 0 {
				return 0
			}
			rem = rem[m:]
		}
	}
	return 0
}

// FetchUserStatus queries Connect-RPC endpoint GetUserStatus for quota, plan, and user details.
func (s *DevinAuthService) FetchUserStatus(ctx context.Context, sessionToken, deviceSeed string) (*DevinUserStatus, error) {
	if s == nil || s.client == nil {
		return nil, errors.New("devin auth service: uninitialized client")
	}

	sessionToken = strings.TrimSpace(sessionToken)
	if sessionToken == "" {
		return nil, errors.New("devin auth service: session token is required")
	}

	reqBody := BuildGetUserStatusRequest(sessionToken, GenerateDeviceFingerprint(deviceSeed))

	endpoint := fmt.Sprintf("%s%s", strings.TrimRight(s.serverBaseURL, "/"), DevinGetUserStatusPath)
	req, errReq := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(reqBody)))
	if errReq != nil {
		return nil, errReq
	}

	req.Header.Set("Authorization", fmt.Sprintf("Basic %s-%s", sessionToken, sessionToken))
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("Content-Type", "application/proto")
	req.Header.Set("Accept", "*/*")
	req.Header["User-Agent"] = []string{""}

	resp, errDo := s.client.Do(req)
	if errDo != nil {
		return nil, errDo
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	respBytes, errRead := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if errRead != nil {
		return nil, errRead
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("devin seat management error (status %d): %s", resp.StatusCode, string(respBytes))
	}

	return ParseGetUserStatusResponse(respBytes)
}
