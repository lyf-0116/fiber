package binder

import (
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
)

// RespHeaderBinding is the respHeader binder for response header.
type RespHeaderBinding struct {
	EnableSplitting bool
}

// Name returns the binding name.
func (*RespHeaderBinding) Name() string {
	return bindingRespHeader
}

// Bind parses the response header and returns the result.
func (b *RespHeaderBinding) Bind(resp *fasthttp.Response, out any) error {
	_, err := b.bindFields(resp, out, fieldsOff)
	return err
}

// BindWithFields parses the response header and returns the paths it read.
func (b *RespHeaderBinding) BindWithFields(resp *fasthttp.Response, out any) (Fields, error) {
	return b.bindFields(resp, out, fieldsOn)
}

func (b *RespHeaderBinding) bindFields(resp *fasthttp.Response, out any, track fieldTracking) (Fields, error) {
	data := acquireBindData(out, 0)
	data.track = track
	defer releaseBindData(data)

	for key, val := range resp.Header.All() {
		k := utils.UnsafeString(key)
		v := utils.UnsafeString(val)
		if err := data.bind(b.Name(), out, k, v, b.EnableSplitting, false); err != nil {
			return Fields{}, err
		}
	}

	if err := data.parse(b.Name(), out); err != nil {
		return Fields{}, err
	}
	return data.fields(), nil
}

// Reset resets the RespHeaderBinding binder.
func (b *RespHeaderBinding) Reset() {
	b.EnableSplitting = false
}
