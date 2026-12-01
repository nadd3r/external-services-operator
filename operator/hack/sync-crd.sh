#!/usr/bin/env bash
# Copies the controller-gen CRD into the Helm chart, wrapped in Helm conditionals.
set -euo pipefail
here="$(cd "$(dirname "$0")/.." && pwd)"
src="$here/config/crd/externalservices.io_externalservices.yaml"
dst="$here/../charts/external-services/templates/crd.yaml"
{
  echo '{{- if .Values.crds.install }}'
  echo '# Generated from operator/config/crd by operator/hack/sync-crd.sh. Do not edit.'
  awk '
    /^---$/ { next }
    /^  annotations:$/ && !done {
      print "  labels:"
      print "    {{- include \"external-services.labels\" . | nindent 4 }}"
      print
      print "    {{- if .Values.crds.keep }}"
      print "    helm.sh/resource-policy: keep"
      print "    {{- end }}"
      done = 1; next
    }
    { print }
  ' "$src"
  echo '{{- end }}'
} > "$dst"
echo "wrote $dst"
