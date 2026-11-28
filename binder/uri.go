package binder

// URIBinding is the binder implementation for populating values from route parameters.
type URIBinding struct{}

// Name returns the binding name.
func (*URIBinding) Name() string {
	return bindingURI
}

// Bind parses the URI parameters and returns the result.
func (b *URIBinding) Bind(params []string, paramsFunc func(key string, defaultValue ...string) string, out any) error {
	_, err := b.bindFields(params, paramsFunc, out, fieldsOff)
	return err
}

// BindWithFields parses the URI parameters and returns the paths it read.
func (b *URIBinding) BindWithFields(params []string, paramsFunc func(key string, defaultValue ...string) string, out any) (Fields, error) {
	return b.bindFields(params, paramsFunc, out, fieldsOn)
}

func (b *URIBinding) bindFields(params []string, paramsFunc func(key string, defaultValue ...string) string, out any, track fieldTracking) (Fields, error) {
	data := acquireBindData(out, len(params))
	data.track = track
	defer releaseBindData(data)

	for _, param := range params {
		data.add(param, paramsFunc(param))
	}

	if err := data.parse(b.Name(), out); err != nil {
		return Fields{}, err
	}
	return data.fields(), nil
}

// Reset resets URIBinding binder.
func (*URIBinding) Reset() {
	// Nothing to reset
}
