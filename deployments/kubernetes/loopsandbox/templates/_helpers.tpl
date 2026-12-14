{{/*
The runtime driver of the API and the worker. The chart runs only the container
driver: the firecracker driver needs /dev/kvm and the Firecracker binary, kernel and
root filesystem on the node, and keeps its microVMs in the API process, so its worker
loops cannot run in a separate pod. Any other value fails the render instead of
starting pods that exit at startup.
*/}}
{{- define "loopsandbox.driver" -}}
{{- $driver := required "driver is required: this chart runs the container driver" .Values.driver -}}
{{- if eq $driver "firecracker" -}}
{{- fail "driver firecracker is not supported by this chart: it needs /dev/kvm and the Firecracker assets on the node, which the chart does not mount. Set driver: container, or run the API with LOOPSANDBOX_DRIVER=firecracker on a KVM host as the README describes" -}}
{{- else if ne $driver "container" -}}
{{- fail (printf "driver %q is not supported by this chart: set driver: container" $driver) -}}
{{- end -}}
{{- $driver -}}
{{- end -}}
