#!/bin/sh
# Render rtsp-node.yaml.tmpl for every edge node (or the node names given) and
# apply it, or delete it again.
#
#   usage: ./apply-nodes.sh [apply|delete] [node ...]
#
#   ./apply-nodes.sh                  apply to every node labelled node-role.kubernetes.io/edge
#   ./apply-nodes.sh node1 node2      apply to these nodes only
#   ./apply-nodes.sh delete           delete from every edge-labelled node
#   ./apply-nodes.sh delete node1     delete from node1 (also works for a node that has left
#                                     the cluster or lost its edge label: name it explicitly)
#   DRY_RUN=1 ./apply-nodes.sh [delete] ...   only print the rendered YAML
#
# Deleting removes the DaemonSet webcam-rtsp-<slug> and the Service webcam-hls-<slug>;
# the webcam on that node loses its stream and live view. Objects that are already
# gone are ignored.
set -eu

action=apply
case "${1:-}" in
  apply|delete) action=$1; shift ;;
esac

dir=$(dirname "$0")
nodes=${*:-$(kubectl get nodes -l node-role.kubernetes.io/edge -o jsonpath='{.items[*].metadata.name}')}
[ -n "$nodes" ] || { echo "no edge nodes found" >&2; exit 1; }

for n in $nodes; do
  slug=$(printf '%s' "$n" | tr 'A-Z.' 'a-z-')
  echo "# $action node $n (webcam-rtsp-$slug, webcam-hls-$slug)" >&2
  out=$(sed -e "s/__NODE__/$n/g" -e "s/__SLUG__/$slug/g" "$dir/rtsp-node.yaml.tmpl")
  if [ "${DRY_RUN:-}" = 1 ]; then
    printf '%s\n---\n' "$out"
  elif [ "$action" = delete ]; then
    printf '%s\n' "$out" | kubectl delete --ignore-not-found -f -
  else
    printf '%s\n' "$out" | kubectl apply -f -
  fi
done
