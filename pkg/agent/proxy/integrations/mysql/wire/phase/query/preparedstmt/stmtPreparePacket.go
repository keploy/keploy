package preparedstmt

import (
	"context"
	"errors"
	"strings"

	"go.keploy.io/server/v3/pkg/models/mysql"
)

//COM_STMT_PREPARE: https://dev.mysql.com/doc/dev/mysql-server/latest/page_protocol_com_stmt_prepare.html

func DecodeStmtPrepare(_ context.Context, data []byte) (*mysql.StmtPreparePacket, error) {
	if len(data) == 0 {
		return nil, errors.New("COM_STMT_PREPARE packet too short: empty")
	}
	packet := &mysql.StmtPreparePacket{
		Command: data[0],
	}

	query := string(data[1:])
	packet.Query = strings.ReplaceAll(query, "\t", "")
	return packet, nil
}
