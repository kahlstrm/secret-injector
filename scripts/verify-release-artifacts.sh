#!/bin/sh

set -eu

dist_dir=dist
artifacts_file="$dist_dir/artifacts.json"
metadata_file="$dist_dir/metadata.json"
expected_archives='[["darwin","amd64"],["darwin","arm64"],["linux","amd64"],["linux","arm64"]]'
expected_images='[["linux","amd64"],["linux","arm64"]]'

for command in cmp docker git jq mktemp tar; do
	if ! command -v "$command" >/dev/null 2>&1; then
		echo "required command not found: $command" >&2
		exit 1
	fi
done

for file in "$artifacts_file" "$metadata_file" "$dist_dir/checksums.txt"; do
	if [ ! -f "$file" ]; then
		echo "release artifact not found: $file" >&2
		exit 1
	fi
done

version=$(jq -er '.version | select(length > 0)' "$metadata_file")
commit=$(jq -er '.commit | select(length > 0)' "$metadata_file")
head_commit=$(git rev-parse HEAD)
if [ "$commit" != "$head_commit" ]; then
	echo "release artifacts were built from $commit, expected $head_commit" >&2
	exit 1
fi

if command -v sha256sum >/dev/null 2>&1; then
	(cd "$dist_dir" && sha256sum -c checksums.txt)
elif command -v shasum >/dev/null 2>&1; then
	(cd "$dist_dir" && shasum -a 256 -c checksums.txt)
else
	echo "required checksum command not found: sha256sum or shasum" >&2
	exit 1
fi

# Each variant is a GoReleaser build with its own archives and images; see
# docs/backend-variants.md. The default variant has an empty name.
gcp_config='{"secrets":{"X":{"source":"gcp_secretmanager","ref":"x"}}}'

verify_variant() {
	variant=$1
	build_id="secret-injector${variant:+-$variant}"
	archive_id="binaries${variant:+-$variant}"

	archive_targets=$(jq -c --arg id "$archive_id" '[.[] | select(.type == "Archive" and .extra.ID == $id) | [.goos, .goarch]] | sort' "$artifacts_file")
	if [ "$archive_targets" != "$expected_archives" ]; then
		echo "unexpected archive targets for $build_id: $archive_targets" >&2
		exit 1
	fi

	image_targets=$(jq -c --arg id "$build_id" '[.[] | select(.type == "Docker Image" and .extra.DockerConfig.ids == [$id]) | [.goos, .goarch]] | sort' "$artifacts_file")
	if [ "$image_targets" != "$expected_images" ]; then
		echo "unexpected Docker image targets for $build_id: $image_targets" >&2
		exit 1
	fi

	for archive in $(jq -r --arg id "$archive_id" '.[] | select(.type == "Archive" and .extra.ID == $id) | .path' "$artifacts_file"); do
		if [ ! -f "$archive" ]; then
			echo "archive not found: $archive" >&2
			exit 1
		fi

		case "${archive##*/}" in
		"${build_id}_${version}_"*) ;;
		*)
			echo "unexpected archive name for $build_id: $archive" >&2
			exit 1
			;;
		esac

		contents=$(tar -tzf "$archive" | LC_ALL=C sort)
		if [ "$contents" != "LICENSE
README.md
secret-injector" ]; then
			echo "unexpected contents in $archive:" >&2
			echo "$contents" >&2
			exit 1
		fi

		goos=$(jq -r --arg path "$archive" '.[] | select(.type == "Archive" and .path == $path) | .goos' "$artifacts_file")
		goarch=$(jq -r --arg path "$archive" '.[] | select(.type == "Archive" and .path == $path) | .goarch' "$artifacts_file")
		binary=$(jq -r --arg id "$build_id" --arg goos "$goos" --arg goarch "$goarch" '.[] | select(.type == "Binary" and .extra.ID == $id and .goos == $goos and .goarch == $goarch) | .path' "$artifacts_file")
		if [ ! -f "$binary" ]; then
			echo "binary not found for $build_id $goos/$goarch: $binary" >&2
			exit 1
		fi
		tar -xOzf "$archive" secret-injector | cmp - "$binary"
	done

	for arch in amd64 arm64; do
		image=$(jq -r --arg id "$build_id" --arg arch "$arch" '.[] | select(.type == "Docker Image" and .extra.DockerConfig.ids == [$id] and .goarch == $arch) | .path' "$artifacts_file")
		if [ -z "$image" ] || [ "$image" = "null" ]; then
			echo "Docker image not found for $build_id linux/$arch" >&2
			exit 1
		fi

		image_os=$(docker image inspect "$image" --format '{{.Os}}')
		image_arch=$(docker image inspect "$image" --format '{{.Architecture}}')
		image_version=$(docker image inspect "$image" --format '{{index .Config.Labels "org.opencontainers.image.version"}}')
		image_commit=$(docker image inspect "$image" --format '{{index .Config.Labels "org.opencontainers.image.revision"}}')
		image_date=$(docker image inspect "$image" --format '{{index .Config.Labels "org.opencontainers.image.created"}}')

		if [ "$image_os/$image_arch" != "linux/$arch" ]; then
			echo "unexpected image platform for $image: $image_os/$image_arch" >&2
			exit 1
		fi
		if [ "$image_version" != "$version" ] || [ "$image_commit" != "$commit" ]; then
			echo "unexpected image metadata for $image" >&2
			exit 1
		fi

		expected_output="secret-injector version $version (commit=$commit date=$image_date)"
		actual_output=$(docker run --rm --platform "linux/$arch" "$image" --version)
		if [ "$actual_output" != "$expected_output" ]; then
			echo "unexpected --version output for $image: $actual_output" >&2
			exit 1
		fi

		# An image must carry exactly the backends its name promises: only the
		# gcp variant accepts a Google Secret Manager source, and the default
		# names the backends it does carry.
		if validate_output=$(docker run --rm --platform "linux/$arch" "$image" validate --config "$gcp_config" 2>&1); then
			accepts_gcp=true
		else
			accepts_gcp=false
		fi
		if [ "$variant" = "gcp" ]; then
			if [ "$accepts_gcp" != true ]; then
				echo "$image rejects gcp_secretmanager: $validate_output" >&2
				exit 1
			fi
		else
			if [ "$accepts_gcp" != false ]; then
				echo "$image accepts gcp_secretmanager but is not the gcp variant" >&2
				exit 1
			fi
			case "$validate_output" in
			*"unknown source \"gcp_secretmanager\": supported sources are 'aws_secretsmanager', 'aws_ssm'"*) ;;
			*)
				echo "unexpected validation error from $image: $validate_output" >&2
				exit 1
				;;
			esac
		fi
	done
}

verify_variant ""
verify_variant gcp

amd64_image=$(jq -r '.[] | select(.type == "Docker Image" and .extra.DockerConfig.ids == ["secret-injector"] and .goarch == "amd64") | .path' "$artifacts_file")
copy_image="secret-injector-release-copy-test:$version"
build_context=
cleanup() {
	docker image rm -f "$copy_image" >/dev/null 2>&1 || true
	if [ -n "$build_context" ]; then
		rm -rf "$build_context"
	fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
build_context=$(mktemp -d)
daemon_builder=$(docker context show)
docker buildx build --builder "$daemon_builder" --load --platform linux/amd64 --build-arg "SOURCE_IMAGE=$amd64_image" -t "$copy_image" -f - "$build_context" <<'EOF'
ARG SOURCE_IMAGE=scratch
FROM ${SOURCE_IMAGE} AS source
FROM scratch
COPY --from=source /secret-injector /secret-injector
ENTRYPOINT ["/secret-injector"]
EOF

copy_output=$(docker run --rm --platform linux/amd64 "$copy_image" --version)
source_output=$(docker run --rm --platform linux/amd64 "$amd64_image" --version)
if [ "$copy_output" != "$source_output" ]; then
	echo "COPY --from image output does not match source image" >&2
	exit 1
fi

echo "Verified GoReleaser artifacts for $version"
