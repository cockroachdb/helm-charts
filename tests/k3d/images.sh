#!/usr/bin/env bash

# images.sh loads the container images into a k3d cluster, for dev-cluster.sh and dev-multi-cluster.sh.

# Run a command and kill it after the given number of seconds. macOS has no timeout command.
run_with_timeout() {
    local deadline=$((SECONDS + $1))
    shift
    "$@" &
    local pid=$!
    while kill -0 "$pid" 2>/dev/null; do
        if ((SECONDS >= deadline)); then
            kill -9 "$pid" 2>/dev/null || true
            wait "$pid" 2>/dev/null || true
            return 124
        fi
        sleep 1
    done
    wait "$pid"
}

# Pull images that don't exist locally and import them into the k3d cluster.
import_container_images() (
    local cluster_name="$1"
    local platform
    platform=$(docker version --format '{{.Server.Os}}/{{.Server.Arch}}') || exit 1
    # Not local, because the trap can't read local variables in bash 3.2 on macOS.
    image_archive=$(mktemp "${TMPDIR:-/tmp}/k3d-images.XXXXXX.tar") || exit 1
    trap 'rm -f "$image_archive"' EXIT

    echo "Pulling and importing required container images..."
    for image in "${REQUIRED_IMAGES[@]}"; do
        if [[ "$(docker image inspect --format '{{.Os}}/{{.Architecture}}' "$image" 2>/dev/null)" != "$platform" ]]; then
            echo "Pulling image: $image"
            docker pull --platform "$platform" "$image" || exit 1
        fi
    done
    # Export only the node platform to avoid importing missing platform manifests.
    docker image save --platform "$platform" -o "$image_archive" "${REQUIRED_IMAGES[@]}" || exit 1
    # The import can lose its Docker connection and then hang.
    for attempt in 1 2; do
        run_with_timeout "${K3D_IMPORT_TIMEOUT:-300}" \
            "${K3D_PATH}" image import "$image_archive" --mode direct -c "${cluster_name}" && exit 0
        echo "Image import attempt ${attempt} failed or timed out"
    done
    exit 1
)
