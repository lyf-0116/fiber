package binder

import (
	"github.com/gofiber/utils/v2"
	"github.com/valyala/fasthttp"
)

// QueryBinding is the query binder for query request body.
type QueryBinding struct {
	EnableSplitting bool
}

// Name returns the binding name.
func (*QueryBinding) Name() string {
	return bindingQuery
}

// Bind parses the request query and returns the result.
func (b *QueryBinding) Bind(reqCtx *fasthttp.Request, out any) error {
	_, err := b.bindFields(reqCtx, out, fieldsOff)
	return err
}

// BindWithFields parses the request query and returns the paths it read.
func (b *QueryBinding) BindWithFields(reqCtx *fasthttp.Request, out any) (Fields, error) {
	return b.bindFields(reqCtx, out, fieldsOn)
}

func (b *QueryBinding) bindFields(reqCtx *fasthttp.Request, out any, track fieldTracking) (Fields, error) {
	args := reqCtx.URI().QueryArgs()
	data := acquireBindData(out, args.Len())
	data.track = track
	defer releaseBindData(data)

	for key, val := range args.All() {
		k := utils.UnsafeString(key)
		v := utils.UnsafeString(val)
		if err := data.bind(b.Name(), out, k, v, b.EnableSplitting, true); err != nil {
			return Fields{}, err
		}
	}

	if err := data.parse(b.Name(), out); err != nil {
		return Fields{}, err
	}
	return data.fields(), nil
}

// Reset resets the QueryBinding binder.
func (b *QueryBinding) Reset() {
	b.EnableSplitting = false
}
