package pluginhost

import "bytes"

// Only the native adapter can guarantee that the receiver will not mutate its input.
func (a *rpcPluginAdapter) binaryAdapter() bool { return a.UsesV2() }
func binaryAdapter(v any) bool {
	a, ok := v.(interface{ binaryAdapter() bool })
	return ok && a.binaryAdapter()
}
func bodyForCall(src []byte, binary, stable bool) []byte {
	if binary && stable {
		return src
	}
	return bytes.Clone(src)
}

// Native calls snapshot unstable data at the guard before asynchronous handoff, not per field.
func adapterBody(src []byte, capability any) []byte {
	return bodyForCall(src, binaryAdapter(capability), true)
}
