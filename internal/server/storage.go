package server

import (
	"io"
	"strconv"
	"strings"
)

func (a *App) buckets(q *request, is func(string, int) bool, notFound error) error {
	p, m, acct := q.parts, q.r.Method, q.account.ID
	// 파일 내용은 모든 노드에 있고 목록은 합의 저장소에 있다. 그래서 요청을 받은 노드가 직접 처리한다.
	switch {
	case is("GET", 4) && p[3] == "replication":
		res, err := a.objects.Replication(q.r.Context(), a.node.Name(), acct, p[2])
		if err != nil {
			return err
		}
		writeJSON(q.w, 200, res)
	case is("GET", 2):
		list, err := a.objects.ListBuckets(acct)
		if err != nil {
			return err
		}
		out := make([]map[string]any, 0, len(list))
		for _, b := range list {
			out = append(out, map[string]any{"name": b.Name, "node": b.Node, "created_at": b.CreatedAt})
		}
		writeJSON(q.w, 200, map[string]any{"buckets": out})
	case is("PUT", 3):
		created, err := a.objects.CreateBucket(acct, p[2])
		if err != nil {
			return err
		}
		status := 200
		if created {
			status = 201
		}
		writeJSON(q.w, status, map[string]any{"name": p[2]})
	case is("DELETE", 3):
		if err := a.objects.DeleteBucket(acct, p[2]); err != nil {
			return err
		}
		q.w.WriteHeader(204)
	case is("GET", 4) && p[3] == "objects":
		query := q.r.URL.Query()
		limit, _ := strconv.Atoi(query.Get("limit"))
		rows, next, err := a.objects.List(acct, p[2], query.Get("prefix"), query.Get("after"), limit)
		if err != nil {
			return err
		}
		out := make([]map[string]any, 0, len(rows))
		for _, o := range rows {
			out = append(out, map[string]any{"key": o.Key, "size": o.Size, "content_type": o.ContentType, "created_at": o.CreatedAt})
		}
		var nextKey any
		if next != "" {
			nextKey = next
		}
		writeJSON(q.w, 200, map[string]any{"objects": out, "next": nextKey})
	case len(p) >= 5 && p[3] == "objects":
		key := strings.Join(p[4:], "/")
		switch m {
		case "PUT":
			ct := q.r.Header.Get("Content-Type")
			if ct == "" {
				ct = "application/octet-stream"
			}
			if len(ct) > 200 {
				ct = ct[:200]
			}
			res, err := a.objects.Put(acct, p[2], key, q.r.Body, ct, q.r.ContentLength)
			if err != nil {
				q.w.Header().Set("Connection", "close") // 남은 본문을 받지 않는다
				return err
			}
			q.bytesIn = res.Size
			writeJSON(q.w, 201, res)
		case "GET", "HEAD":
			meta, f, err := a.objects.Get(acct, p[2], key)
			if err != nil {
				return err
			}
			defer f.Close()
			// 사용자가 올린 내용은 브라우저가 페이지로 해석하지 못하게 내려 준다
			h := q.w.Header()
			h.Set("Content-Type", meta.ContentType)
			h.Set("Content-Length", strconv.FormatInt(meta.Size, 10))
			h.Set("ETag", `"`+meta.Hash+`"`)
			h.Set("X-Content-Type-Options", "nosniff")
			h.Set("Content-Disposition", "attachment")
			h.Set("Content-Security-Policy", "sandbox")
			h.Set("Cache-Control", "private, no-cache")
			q.w.WriteHeader(200)
			if m == "GET" {
				_, _ = io.Copy(q.w, f)
			}
		case "DELETE":
			if err := a.objects.Delete(acct, p[2], key); err != nil {
				return err
			}
			q.w.WriteHeader(204)
		default:
			return notFound
		}
	default:
		return notFound
	}
	return nil
}
