package mysql

import (
	"testing"

	"go.keploy.io/server/v3/pkg/models"
	mysqlModels "go.keploy.io/server/v3/pkg/models/mysql"
)

func TestMySQLConcurrentKeysRegistered(t *testing.T) {
	keys, ok := models.ConcurrentKeysOf(models.MySQL)
	if !ok {
		t.Fatal("models.MySQL ConcurrentKeys not registered")
	}

	makeQuery := func(name, q, val string) *models.Mock {
		return &models.Mock{
			Name: name,
			Kind: models.MySQL,
			Spec: models.MockSpec{
				MySQLRequests: []mysqlModels.Request{{
					PacketBundle: mysqlModels.PacketBundle{
						Header:  &mysqlModels.PacketInfo{Type: "COM_QUERY"},
						Message: &mysqlModels.QueryPacket{Query: q},
					},
				}},
				MySQLResponses: []mysqlModels.Response{{
					PacketBundle: mysqlModels.PacketBundle{
						Header: &mysqlModels.PacketInfo{Type: "TextResultSet"},
						Message: &mysqlModels.TextResultSet{
							Rows: []*mysqlModels.TextRow{{
								Values: []mysqlModels.ColumnEntry{{Name: "val", Value: val}},
							}},
						},
					},
				}},
			},
		}
	}

	mA := makeQuery("q1", "SELECT val FROM items WHERE id = 'a'", "A")
	mB := makeQuery("q2", "SELECT val FROM items WHERE id = 'b'", "B")
	mSame1 := makeQuery("s1", "SELECT val FROM items WHERE id = 'shared'", "one")
	mSame2 := makeQuery("s2", "SELECT val FROM items WHERE id = 'shared'", "two")

	stA, okA := keys.Statement(mA)
	stB, okB := keys.Statement(mB)
	if !okA || !okB || stA != stB {
		t.Fatalf("Statement(mA)=(%q,%v) Statement(mB)=(%q,%v), want equal normalized statement", stA, okA, stB, okB)
	}
	reqA, _ := keys.Request(mA, nil)
	reqB, _ := keys.Request(mB, nil)
	if reqA == reqB {
		t.Fatalf("distinct MySQL queries produced equal Request key %q", reqA)
	}
	reqS1, _ := keys.Request(mSame1, nil)
	reqS2, _ := keys.Request(mSame2, nil)
	if reqS1 != reqS2 {
		t.Fatalf("identical MySQL queries produced different Request keys: %q vs %q", reqS1, reqS2)
	}
	ansS1, _ := keys.Answer(mSame1, nil)
	ansS2, _ := keys.Answer(mSame2, nil)
	if ansS1 == ansS2 {
		t.Fatalf("distinct MySQL answers produced equal Answer key %q", ansS1)
	}
	if ok, why := keys.Shareable(mA); !ok {
		t.Fatalf("clean MySQL query should be shareable, got why=%q", why)
	}

	// Protocol-phase handshake is NOT shareable.
	hs := &models.Mock{
		Name: "hs",
		Kind: models.MySQL,
		Spec: models.MockSpec{
			MySQLRequests: []mysqlModels.Request{{
				PacketBundle: mysqlModels.PacketBundle{
					Header:  &mysqlModels.PacketInfo{Type: "HandshakeResponse41"},
					Message: &mysqlModels.HandshakeResponse41Packet{},
				},
			}},
		},
	}
	if ok, _ := keys.Shareable(hs); ok {
		t.Fatal("MySQL handshake must not be shareable")
	}
}
