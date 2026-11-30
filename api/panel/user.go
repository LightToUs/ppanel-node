package panel

import (
	"context"
	"fmt"
	"path"
	"time"

	"encoding/json/jsontext"
	"encoding/json/v2"
)

type OnlineUser struct {
	UID      int    `json:"uid"`
	IP       string `json:"ip,omitempty"`
	PeerID   string `json:"peer_id,omitempty"`
	TunnelIP string `json:"tunnel_ip,omitempty"`
}

type UserInfo struct {
	Id                  int      `json:"id"`
	Uuid                string   `json:"uuid"`
	SpeedLimit          int      `json:"speed_limit"`
	DeviceLimit         int      `json:"device_limit"`
	QuotaRequired       bool     `json:"quota_required"`
	QuotaEpoch          int64    `json:"quota_epoch"`
	Placeholder         bool     `json:"placeholder"`
	PeerId              string   `json:"peer_id"`
	PublicKey           string   `json:"public_key"`
	AllowedIPs          []string `json:"allowed_ips"`
	PreSharedKey        string   `json:"pre_shared_key"`
	PersistentKeepalive int      `json:"persistent_keepalive"`
}

type UserListBody struct {
	Users []UserInfo `json:"users"`
}

type UserOnlineBody struct {
	Users []OnlineUser `json:"users"`
}

type UserOnlineSnapshotBody struct {
	Users      []OnlineUser `json:"users"`
	ReportedAt int64        `json:"reported_at"`
}

type AccessEvent struct {
	EventID      string `json:"event_id"`
	UID          int    `json:"uid"`
	ClientIP     string `json:"client_ip,omitempty"`
	PeerID       string `json:"peer_id,omitempty"`
	TunnelIP     string `json:"tunnel_ip,omitempty"`
	EndpointPort int    `json:"endpoint_port,omitempty"`
	ConnectedAt  int64  `json:"connected_at"`
}

type AccessEventBody struct {
	Events     []AccessEvent `json:"events"`
	ReportedAt int64         `json:"reported_at"`
}

type AbuseAggregate struct {
	EventID                 string `json:"event_id"`
	UID                     int    `json:"uid"`
	Category                string `json:"category"`
	Protocol                string `json:"protocol"`
	Count                   uint64 `json:"count"`
	WindowEventCount        uint64 `json:"window_event_count,omitempty"`
	UniqueTargetCount       uint64 `json:"unique_target_count,omitempty"`
	UniqueTargetPrefixCount uint64 `json:"unique_target_prefix_count,omitempty"`
	UniqueTargetPortCount   uint64 `json:"unique_target_port_count,omitempty"`
	ActiveWindowCount       uint64 `json:"active_window_count,omitempty"`
	BucketStart             int64  `json:"bucket_start"`
	FirstSeenAt             int64  `json:"first_seen_at"`
	LastSeenAt              int64  `json:"last_seen_at"`
	SampleTarget            string `json:"sample_target,omitempty"`
}

type AbuseAggregateBody struct {
	ManagedInstanceID int64            `json:"managed_instance_id,omitempty"`
	Aggregates        []AbuseAggregate `json:"aggregates"`
	ReportedAt        int64            `json:"reported_at"`
}

type AliveMap struct {
	Alive map[int]int `json:"alive"`
}

func (c *ClientV1) GetUserList(ctx context.Context) ([]UserInfo, error) {
	const p = "/v1/server/user"
	r, err := c.Client.R().
		SetContext(ctx).
		SetHeader("If-None-Match", c.userEtag).
		ForceContentType("application/json").
		SetDoNotParseResponse(true).
		Get(p)
	if r == nil || r.RawResponse == nil {
		return nil, fmt.Errorf("服务端响应为空")
	}
	defer r.RawResponse.Body.Close()

	if r.StatusCode() == 304 {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("访问 %s 失败: %s", path.Join(c.APIHost+p), err)
	}
	if r.StatusCode() >= 400 {
		body := r.Body()
		return nil, fmt.Errorf("访问 %s 失败: %s", path.Join(c.APIHost+p), string(body))
	}
	userlist := &UserListBody{
		Users: make([]UserInfo, 0),
	}
	dec := jsontext.NewDecoder(r.RawResponse.Body)
	for {
		tok, err := dec.ReadToken()
		if err != nil {
			return nil, fmt.Errorf("解码用户列表失败: %w", err)
		}
		if tok.Kind() == '"' && tok.String() == "users" {
			break
		}
	}
	tok, err := dec.ReadToken()
	if err != nil {
		return nil, fmt.Errorf("解码用户列表失败: %w", err)
	}
	if tok.Kind() != '[' {
		return nil, fmt.Errorf(`解码用户列表失败: "users"非数组`)
	}
	for dec.PeekKind() != ']' {
		val, err := dec.ReadValue()
		if err != nil {
			return nil, fmt.Errorf("解码用户列表失败: 读取用户对象失败: %w", err)
		}
		var u UserInfo
		if err := json.Unmarshal(val, &u); err != nil {
			return nil, fmt.Errorf("解码用户列表失败: 读取用户对象失败: %w", err)
		}
		userlist.Users = append(userlist.Users, u)
	}
	c.userEtag = r.Header().Get("ETag")
	return userlist.Users, nil
}

func (c *ClientV1) ResetUserETag() {
	c.userEtag = ""
}

func (c *ClientV1) GetUserAlive() (map[int]int, error) {
	c.AliveMap = &AliveMap{}
	c.AliveMap.Alive = make(map[int]int)
	/*const path = "/v1/server/alivelist"
	r, err := c.client.R().
		ForceContentType("application/json").
		Get(path)
	if err != nil || r.StatusCode() >= 399 {
		c.AliveMap.Alive = make(map[int]int)
	}
	if r == nil || r.RawResponse == nil {
		fmt.Printf("received nil response or raw response")
		c.AliveMap.Alive = make(map[int]int)
	}
	defer r.RawResponse.Body.Close()
	if err := json.Unmarshal(r.Body(), c.AliveMap); err != nil {
		//fmt.Printf("unmarshal user alive list error: %s", err)
		c.AliveMap.Alive = make(map[int]int)
	}
	*/
	return c.AliveMap.Alive, nil
}

type ServerPushUserTrafficRequest struct {
	BatchID string        `json:"batch_id,omitempty"`
	Traffic []UserTraffic `json:"traffic"`
}

type serverPushUserTrafficResponse struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
}

type UserTraffic struct {
	UID      int   `json:"uid"`
	Upload   int64 `json:"upload"`
	Download int64 `json:"download"`
}

func (c *ClientV1) ReportUserTraffic(
	ctx context.Context,
	batchID string,
	userTraffic *[]UserTraffic,
) error {
	traffic := make([]UserTraffic, 0)
	for _, t := range *userTraffic {
		traffic = append(traffic, UserTraffic{
			UID:      t.UID,
			Upload:   t.Upload,
			Download: t.Download,
		})
	}
	p := "/v1/server/push"
	req := ServerPushUserTrafficRequest{
		BatchID: batchID,
		Traffic: traffic,
	}
	r, err := c.Client.R().
		SetContext(ctx).
		SetBody(req).
		ForceContentType("application/json").
		Post(p)
	if err != nil {
		return fmt.Errorf("访问 %s 失败: %s", path.Join(c.APIHost+p), err)
	}
	if r.StatusCode() >= 400 {
		body := r.Body()
		return fmt.Errorf("访问 %s 失败: %s", path.Join(c.APIHost+p), string(body))
	}
	if len(r.Body()) > 0 {
		var response serverPushUserTrafficResponse
		if err = json.Unmarshal(r.Body(), &response); err != nil {
			return fmt.Errorf("解析 %s 响应失败: %w", path.Join(c.APIHost+p), err)
		}
		if response.Code != 0 && response.Code != 200 {
			return fmt.Errorf("访问 %s 失败: %s", path.Join(c.APIHost+p), response.Msg)
		}
	}

	return nil
}

func (c *ClientV1) ReportNodeOnlineUsers(ctx context.Context, data *[]OnlineUser) error {
	const p = "/v1/server/online"
	users := UserOnlineBody{
		Users: *data,
	}
	r, err := c.Client.R().
		SetContext(ctx).
		SetBody(users).
		ForceContentType("application/json").
		Post(p)
	if err != nil {
		return fmt.Errorf("访问 %s 失败: %s", path.Join(c.APIHost+p), err)
	}
	if r.StatusCode() >= 400 {
		body := r.Body()
		return fmt.Errorf("访问 %s 失败: %s", path.Join(c.APIHost+p), string(body))
	}

	return nil
}

func (c *ClientV1) ReportNodeOnlineSnapshot(ctx context.Context, data *[]OnlineUser) error {
	const p = "/v2/node/online/snapshot"
	body := UserOnlineSnapshotBody{
		Users:      *data,
		ReportedAt: time.Now().UnixMilli(),
	}
	_, err := c.postSignedJSON(ctx, p, body)
	return err
}

func (c *ClientV1) ReportAccessEvents(ctx context.Context, events []AccessEvent) error {
	if len(events) == 0 {
		return nil
	}
	const p = "/v2/node/access/events"
	body := AccessEventBody{
		Events:     events,
		ReportedAt: time.Now().UnixMilli(),
	}
	response, err := c.postSignedJSON(ctx, p, body)
	if err != nil {
		return err
	}
	var result struct {
		Code uint32 `json:"code"`
		Msg  string `json:"msg"`
	}
	if err = json.Unmarshal(response, &result); err != nil {
		return fmt.Errorf("decode access event response: %w", err)
	}
	if result.Code != 0 && result.Code != 200 {
		return fmt.Errorf("report access events failed with business code %d: %s", result.Code, result.Msg)
	}
	return nil
}

func (c *ClientV1) ReportAbuseAggregates(ctx context.Context, aggregates []AbuseAggregate) error {
	if len(aggregates) == 0 {
		return nil
	}
	const p = "/v2/node/abuse/aggregates"
	body := AbuseAggregateBody{
		ManagedInstanceID: c.ManagedInstanceID,
		Aggregates:        aggregates,
		ReportedAt:        time.Now().UnixMilli(),
	}
	response, err := c.postSignedJSON(ctx, p, body)
	if err != nil {
		return err
	}
	var result struct {
		Code uint32 `json:"code"`
		Msg  string `json:"msg"`
	}
	if err = json.Unmarshal(response, &result); err != nil {
		return fmt.Errorf("decode abuse aggregate response: %w", err)
	}
	if result.Code != 0 && result.Code != 200 {
		return fmt.Errorf("report abuse aggregates failed with business code %d: %s", result.Code, result.Msg)
	}
	return nil
}
