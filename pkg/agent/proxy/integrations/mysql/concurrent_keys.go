package mysql

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"go.keploy.io/server/v3/pkg/models"
	mysqlModels "go.keploy.io/server/v3/pkg/models/mysql"
)

func init() {
	models.RegisterConcurrentKeys(models.MySQL, mysqlConcurrentKeys())
}

// mysqlConcurrentKeys returns models.ConcurrentKeys for models.MySQL so
// keploy record's full round and legacy migration can share MySQL data-query
// mocks recorded while multiple tests' requests were open simultaneously and
// settle exact ownership without false greens or swapped answers.
func mysqlConcurrentKeys() models.ConcurrentKeys {
	return models.ConcurrentKeys{
		Statement: mysqlConcurrentStatement,
		Request:   mysqlConcurrentRequest,
		Answer:    mysqlConcurrentAnswer,
		Positions: mysqlConcurrentPositions,
		Shareable: mysqlConcurrentShareable,
		Describe:  mysqlConcurrentDescribe,
	}
}

func mysqlDataRequest(m *models.Mock) (cmd string, sqlText string, params []mysqlModels.Parameter, ok bool) {
	if m == nil || len(m.Spec.MySQLRequests) == 0 {
		return "", "", nil, false
	}
	req := m.Spec.MySQLRequests[0]
	switch msg := req.Message.(type) {
	case *mysqlModels.QueryPacket:
		if msg == nil || strings.TrimSpace(msg.Query) == "" {
			return "", "", nil, false
		}
		return "COM_QUERY", strings.TrimSpace(msg.Query), msg.Parameters, true
	case *mysqlModels.StmtExecutePacket:
		if msg == nil {
			return "", "", nil, false
		}
		q := req.PacketBundle.StoredQuery()
		if q == "" {
			q = fmt.Sprintf("stmt#%d", msg.StatementID)
		}
		return "COM_STMT_EXECUTE", q, msg.Parameters, true
	default:
		return "", "", nil, false
	}
}

func mysqlNormalizeSQL(sqlText string) string {
	var b strings.Builder
	b.Grow(len(sqlText))
	inSpace := false
	for i := 0; i < len(sqlText); {
		c := sqlText[i]
		switch {
		case c == '`':
			// Preserve backquoted identifiers verbatim.
			j := i + 1
			for j < len(sqlText) {
				if sqlText[j] == '`' {
					if j+1 < len(sqlText) && sqlText[j+1] == '`' {
						j += 2
						continue
					}
					j++
					break
				}
				j++
			}
			b.WriteString(sqlText[i:j])
			inSpace = false
			i = j
		case c == '\'':
			// Mask single-quoted string literals.
			j := i + 1
			for j < len(sqlText) {
				if sqlText[j] == '\\' && j+1 < len(sqlText) {
					j += 2
					continue
				}
				if sqlText[j] == '\'' {
					if j+1 < len(sqlText) && sqlText[j+1] == '\'' {
						j += 2
						continue
					}
					j++
					break
				}
				j++
			}
			b.WriteByte('?')
			inSpace = false
			i = j
		case c >= '0' && c <= '9' && (i == 0 || !isSQLIdentChar(sqlText[i-1])):
			j := i + 1
			for j < len(sqlText) && ((sqlText[j] >= '0' && sqlText[j] <= '9') || sqlText[j] == '.') {
				j++
			}
			if j < len(sqlText) && isSQLIdentChar(sqlText[j]) {
				b.WriteString(sqlText[i:j])
			} else {
				b.WriteByte('?')
			}
			inSpace = false
			i = j
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			if !inSpace && b.Len() > 0 {
				b.WriteByte(' ')
				inSpace = true
			}
			i++
		default:
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			b.WriteByte(c)
			inSpace = false
			i++
		}
	}
	return strings.TrimSpace(b.String())
}

func isSQLIdentChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '$'
}

func mysqlConcurrentShareable(m *models.Mock) (bool, string) {
	if m == nil || m.IsProtocolPhase() || m.OutsideTestScopes() {
		return false, "outside test scopes"
	}
	if _, _, _, ok := mysqlDataRequest(m); !ok {
		return false, "non-query command"
	}
	if len(m.Spec.ReqBodyNoise) > 0 || len(m.Noise) > 0 {
		return false, "noise"
	}
	if len(m.Spec.Variables) > 0 {
		return false, "variables"
	}
	if len(m.Spec.Clocks) > 0 {
		return false, "clocks"
	}
	if len(m.Spec.Correlations) > 0 {
		return false, "correlations"
	}
	return true, ""
}

func mysqlConcurrentStatement(m *models.Mock) (string, bool) {
	cmd, sqlText, _, ok := mysqlDataRequest(m)
	if !ok {
		return "", false
	}
	return cmd + "|" + mysqlNormalizeSQL(sqlText), true
}

func mysqlConcurrentPositions(m *models.Mock) map[string]string {
	out := map[string]string{}
	cmd, sqlText, params, ok := mysqlDataRequest(m)
	if !ok {
		return out
	}
	if cmd == "COM_QUERY" {
		out["query"] = sqlText
	}
	for i, p := range params {
		key := fmt.Sprintf("bind.$%d", i+1)
		if p.Name != "" {
			key = "bind." + p.Name
		}
		out[key] = fmt.Sprintf("%d:%v", p.Type, p.Value)
	}
	return out
}

func mysqlConcurrentRequest(m *models.Mock, excused []string) (string, bool) {
	stmt, ok := mysqlConcurrentStatement(m)
	if !ok {
		return "", false
	}
	ex := make(map[string]bool, len(excused))
	for _, k := range excused {
		ex[k] = true
	}
	pos := mysqlConcurrentPositions(m)
	keys := make([]string, 0, len(pos))
	for k := range pos {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(stmt)
	for _, k := range keys {
		b.WriteByte('\x00')
		b.WriteString(k)
		b.WriteByte('=')
		if ex[k] {
			b.WriteByte('*')
		} else {
			b.WriteString(pos[k])
		}
	}
	return b.String(), true
}

func mysqlConcurrentAnswer(m *models.Mock, echoes []string) (string, bool) {
	if m == nil || len(m.Spec.MySQLResponses) == 0 {
		return "", false
	}
	var b strings.Builder
	for i, resp := range m.Spec.MySQLResponses {
		if i > 0 {
			b.WriteByte('\x01')
		}
		if resp.Header != nil {
			b.WriteString(resp.Header.Type)
		}
		b.WriteByte(':')
		switch msg := resp.Message.(type) {
		case *mysqlModels.TextResultSet:
			if msg != nil {
				b.WriteString("rows=")
				b.WriteString(strconv.Itoa(len(msg.Rows)))
				for _, row := range msg.Rows {
					b.WriteByte('|')
					if row == nil {
						continue
					}
					for j, col := range row.Values {
						if j > 0 {
							b.WriteByte(',')
						}
						b.WriteString(col.Name)
						b.WriteByte('=')
						b.WriteString(fmt.Sprint(col.Value))
					}
				}
			}
		case *mysqlModels.BinaryProtocolResultSet:
			if msg != nil {
				b.WriteString("brows=")
				b.WriteString(strconv.Itoa(len(msg.Rows)))
				for _, row := range msg.Rows {
					b.WriteByte('|')
					if row == nil {
						continue
					}
					for j, col := range row.Values {
						if j > 0 {
							b.WriteByte(',')
						}
						b.WriteString(col.Name)
						b.WriteByte('=')
						b.WriteString(fmt.Sprint(col.Value))
					}
				}
			}
		case *mysqlModels.OKPacket:
			if msg != nil {
				b.WriteString(fmt.Sprintf("ok:aff=%d,id=%d,info=%s", msg.AffectedRows, msg.LastInsertID, msg.Info))
			}
		case *mysqlModels.ERRPacket:
			if msg != nil {
				b.WriteString(fmt.Sprintf("err:code=%d,state=%s,msg=%s", msg.ErrorCode, msg.SQLState, msg.ErrorMessage))
			}
		default:
			if raw, err := json.Marshal(msg); err == nil {
				b.Write(raw)
			} else {
				b.WriteString(fmt.Sprint(msg))
			}
		}
	}
	ans := b.String()
	if len(echoes) > 0 {
		pos := mysqlConcurrentPositions(m)
		for _, k := range echoes {
			if v := pos[k]; v != "" {
				ans = strings.ReplaceAll(ans, v, "<"+k+">")
			}
		}
	}
	return ans, true
}

func mysqlConcurrentDescribe(m *models.Mock) (string, string) {
	cmd, sqlText, _, ok := mysqlDataRequest(m)
	if !ok {
		return "MySQL", models.MockSummaryFromSpec(m)
	}
	return "MySQL", cmd + " " + mysqlNormalizeSQL(sqlText)
}
