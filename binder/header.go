package binder

import (
	"github.com/gofiber/fiber/v3/internal/fieldname"
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
)

// HeaderBinding is the binder implementation used to populate values from HTTP headers.
type HeaderBinding struct {
	EnableSplitting bool
}

// Name returns the binding name.
func (*HeaderBinding) Name() string {
	return bindingHeader
}

// Bind parses the request header and returns the result.
func (b *HeaderBinding) Bind(req *fasthttp.Request, out any) error {
	_, err := b.bindFields(req, out, fieldsOff)
	return err
}

// BindWithFields parses the request header and returns the paths it read.
func (b *HeaderBinding) BindWithFields(req *fasthttp.Request, out any) (Fields, error) {
	return b.bindFields(req, out, fieldsOn)
}

func (b *HeaderBinding) bindFields(req *fasthttp.Request, out any, track fieldTracking) (Fields, error) {
	data := acquireBindData(out, 0)
	data.track = track
	defer releaseBindData(data)

	for key, val := range req.Header.All() {
		k := utils.UnsafeString(key)
		v := utils.UnsafeString(fieldname.Retain(key, val))
		if err := data.bind(b.Name(), out, k, v, b.EnableSplitting, false); err != nil {
			return Fields{}, err
		}
	}

	if err := data.parse(b.Name(), out); err != nil {
		return Fields{}, err
	}
	return data.fields(), nil
}

// Reset resets the HeaderBinding binder.
func (b *HeaderBinding) Reset() {
	b.EnableSplitting = false
}
