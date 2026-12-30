package anycubic

import (
	"context"
	"errors"
	"net/http"
	"strings"
)

const (
	pathOrder       = "/work/operation/sendOrder"
	orderOpenCamera = "1001"
)

var ErrNoCamera = errors.New("the printer sent no camera channel")

type Ticket struct {
	AppID      string `json:"app_id"`
	Channel    string `json:"channel"`
	Token      string `json:"token"`
	ViewerUID  int64  `json:"viewer_uid"`
	PrinterUID int64  `json:"printer_uid"`
	Mode       string `json:"mode"`
	Key        string `json:"key"`
	Salt       string `json:"salt"`
}

func (c *Client) OpenCamera(ctx context.Context, printerID int64) (Ticket, error) {
	var opened struct {
		Stream struct {
			AppID      string `json:"appid"`
			Channel    string `json:"channel"`
			Token      string `json:"rtc_token"`
			ViewerUID  number `json:"client_uid"`
			PrinterUID number `json:"uid"`
			Mode       string `json:"encryption_mode"`
			Key        string `json:"encryption_key"`
			Salt       string `json:"encryption_kdf_salt"`
		} `json:"shengwang"`
		Device struct {
			UID number `json:"uid"`
		} `json:"shengwang_device"`
	}
	order := map[string]any{"order_id": orderOpenCamera, "printer_id": printerID, "shengwang_rtc_support": true}
	if err := c.read(ctx, http.MethodPost, pathOrder, nil, order, &opened); err != nil {
		return Ticket{}, err
	}
	stream := opened.Stream
	if stream.AppID == "" || stream.Channel == "" {
		return Ticket{}, ErrNoCamera
	}
	ticket := Ticket{
		AppID: stream.AppID, Channel: stream.Channel, Token: stream.Token,
		ViewerUID: int64(stream.ViewerUID), PrinterUID: int64(stream.PrinterUID),
		Mode: strings.ReplaceAll(strings.ToLower(stream.Mode), "_", "-"), Key: stream.Key, Salt: stream.Salt,
	}
	if opened.Device.UID != 0 {
		ticket.PrinterUID = int64(opened.Device.UID)
	}
	if ticket.Mode != "" && ticket.Mode != "none" && (ticket.Key == "" || ticket.Salt == "") {
		return Ticket{}, ErrNoCamera
	}
	return ticket, nil
}
