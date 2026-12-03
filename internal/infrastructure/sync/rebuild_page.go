package sync

import (
	"context"
	"database/sql"
)

// rebuildPageSize 启动重建时每页读取的行数;测试可调小以覆盖跨页。
var rebuildPageSize = 500

// scanByCursor 按唯一键游标分页读取:首页执行 firstPageSQL,之后每页执行 nextPageSQL,
// 以上一页最后一行的唯一键作为下界(WHERE key > 游标 ORDER BY key LIMIT n),
// 每页都是一次唯一键上的范围扫描,不用 OFFSET,不会为翻页重新遍历前面的行。
//
// 两条 SQL 都必须按同一唯一键排序,并以 LIMIT ? 作为最后一个参数。
// scanRow 读取并处理当前行,返回该行作为游标时 nextPageSQL 所需的参数(不含 LIMIT)。
// 返回行数少于 rebuildPageSize 即表示已读完。
func scanByCursor(ctx context.Context, db *sql.DB, firstPageSQL, nextPageSQL string,
	scanRow func(rows *sql.Rows) (cursor []any, err error)) error {
	var cursor []any
	for {
		query, args := firstPageSQL, []any{rebuildPageSize}
		if cursor != nil {
			query, args = nextPageSQL, append(append([]any{}, cursor...), rebuildPageSize)
		}
		n, last, err := scanPage(ctx, db, query, args, scanRow)
		if err != nil {
			return err
		}
		if n < rebuildPageSize {
			return nil
		}
		cursor = last
	}
}

func scanPage(ctx context.Context, db *sql.DB, query string, args []any,
	scanRow func(rows *sql.Rows) ([]any, error)) (int, []any, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = rows.Close() }()
	n := 0
	var last []any
	for rows.Next() {
		if last, err = scanRow(rows); err != nil {
			return n, nil, err
		}
		n++
	}
	return n, last, rows.Err()
}
