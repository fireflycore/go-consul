package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	wire "github.com/fireflycore/go-control-contract/agent"
)

// ErrInvalidReceipt 表示无法确认响应符合当前管理协议。
var ErrInvalidReceipt = errors.New("invalid sidecar management receipt")

// HttpClient 限定管理命令访问的地址、超时和响应大小。
type HttpClient struct {
	// 本机代理管理接口的根地址。
	baseURL string
	// 禁用重定向的 HTTP 客户端。
	client *http.Client
}

// validateEndpoints 校验管理命令和监听地址的来源约束。
func validateEndpoints(cfg SidecarAgentConfig) error {
	base, err := url.Parse(cfg.BaseURL)
	watch, werr := url.Parse(cfg.WatchURL)
	valid := func(u *url.URL) bool {
		return u != nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && !u.ForceQuery && u.Fragment == ""
	}
	if err != nil || werr != nil || !valid(base) || !valid(watch) || base.Scheme != watch.Scheme || base.Host != watch.Host {
		return errors.New("sidecar URLs must share an HTTP(S) origin without credentials, query or fragment")
	}
	return nil
}

// noRedirect 禁止携带会话信息跟随重定向。
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// NewHttpClient 创建带请求超时和重定向限制的客户端。
func NewHttpClient(baseURL string, timeout time.Duration) *HttpClient {
	return &HttpClient{
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		client: &http.Client{
			Timeout:       timeout,
			CheckRedirect: noRedirect,
		},
	}
}

// post 发送管理命令并在限制内读取和解码回执。
func (c *HttpClient) post(ctx context.Context, path string, cmd any) (Receipt, error) {
	data, err := json.Marshal(cmd)
	if err != nil {
		return Receipt{}, err
	}
	if len(data) > wire.MaxRequestBytes {
		return Receipt{}, errors.New("sidecar management request exceeds 64 KiB")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(data))
	if err != nil {
		return Receipt{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	res, err := c.client.Do(req)
	if err != nil {
		return Receipt{}, err
	}
	defer res.Body.Close()
	// 管理命令的响应体上限为 256 KiB，多读一个字节以识别超限响应。
	const limit = 256 << 10
	body, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return Receipt{}, err
	}
	if len(body) > limit {
		return Receipt{}, ErrInvalidReceipt
	}
	s, err := decodeSidecarResponse(path, res.StatusCode, body)
	// 拒绝响应格式损坏时，不能据此确定实例不存在或重试写入。
	if res.StatusCode >= 400 && res.StatusCode < 500 && errors.Is(err, ErrInvalidReceipt) {
		return Receipt{}, errors.Join(ErrInvalidReceipt, &SidecarAPIError{
			Method:     http.MethodPost,
			Path:       path,
			StatusCode: res.StatusCode,
		})
	}
	return s, err
}

// apiCode 只按已解析的协议错误码判断失败类型。
func apiCode(err error, code string) bool {
	var e *SidecarAPIError
	return errors.As(err, &e) && e.Code == code
}

// 只采信约定的错误码，服务端消息和原始响应可能包含敏感数据。
func decodeSidecarResponse(path string, status int, body []byte) (Receipt, error) {
	env, err := wire.Decode[wire.Envelope[*Receipt]](body)
	if err != nil || env.Version != wire.Version || env.GeneratedAt.IsZero() || env.Success != (status == 200) || (env.Success && env.Code == "offline_pending") {
		return Receipt{}, ErrInvalidReceipt
	}
	var present struct {
		// 成功标记必须显式返回，指针用于区分缺失和失败。
		Success *bool `json:"success"`
		// 下线回执需要额外核对远端确认标记。
		Data struct {
			// 未返回确认标记与远端尚未确认具有不同的协议含义。
			Remote *bool `json:"remote_confirmed"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &present) != nil || present.Success == nil {
		return Receipt{}, ErrInvalidReceipt
	}
	var failure error
	if !env.Success {
		if !wire.ValidFailure(path, status, env.Code) {
			return Receipt{}, ErrInvalidReceipt
		}
		failure = &SidecarAPIError{
			Method:     http.MethodPost,
			Path:       path,
			StatusCode: status,
			Code:       env.Code,
		}
		if env.Code != "offline_pending" {
			return Receipt{}, failure
		}
	}
	if env.Data == nil || present.Data.Remote == nil || !env.Data.ValidFor(path, env.Code) {
		return Receipt{}, ErrInvalidReceipt
	}
	return *env.Data, failure
}
