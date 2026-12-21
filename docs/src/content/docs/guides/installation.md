---
title: Installation
description: Guide on how to install Koito to start tracking your listening history.
---

## Podman

By far the easiest way to get up and running with Koito is using Podman. Here is an example systemd Quadlet unit to get you up and running in minutes:

```ini title="koito.container"
[Unit]
Description=Koito scrobbler

[Container]
Image=ghcr.io/mradityaalok/koito-india-deezer:latest
ContainerName=koito
PublishPort=4110:4110
Volume=koito-data:/etc/koito

[Service]
Restart=on-failure

[Install]
WantedBy=default.target
```

Install and start it with:

```sh
mkdir -p ~/.config/containers/systemd
cp koito.container ~/.config/containers/systemd/
systemctl --user daemon-reload
systemctl --user enable --now koito
```

Run `loginctl enable-linger` once if you want Koito to start at boot without an interactive login. View logs with `journalctl --user -u koito`, and update by pulling a new image (`podman pull ghcr.io/mradityaalok/koito-india-deezer:latest`) followed by `systemctl --user restart koito`.

Alternatively, build the image yourself with `podman build -f Containerfile -t ghcr.io/mradityaalok/koito-india-deezer:latest .`, or run it directly:

```sh
podman run -d --name koito -p 4110:4110 -v koito-data:/etc/koito ghcr.io/mradityaalok/koito-india-deezer:latest
```

:::note
Koito uses SQLite for all new installations as of `v0.2.1`. If you are running a version older than that, you will need to set `KOITO_SQLITE_ENABLED=true`.
:::

You can find a full list of configuration options in the [configuration reference](/reference/configuration).

## Build from source

If you don't want to use Podman, you can also build the application from source.

**Note that no support is provided when running Koito built from source.**

First, you need to install dependencies. Koito relies on `make`, `yarn` for building the client, and `libvips-dev` to process images.

```sh
sudo apt install libvips-dev make npm
sudo npm install --global yarn
```

If you aren't installing on an Ubuntu or Debian based system, you can easily find ways to install make, npm, and yarn by googling, and you can find other ways to install `libvips-dev` on the [libvips wiki](https://github.com/libvips/libvips/wiki/).

Then, clone the repository and execute the build command using the included Makefile:

```sh
git clone https://github.com/gabehf/koito && cd koito
make build
```

When the build is finished, you can run the executable at the root of the directory.

```sh
./koito
```

Then, navigate your browser to `localhost:4110` to enter your Koito instance.
