# wincontrol with its RDP client (libfreerdp 3), FFmpeg with VAAPI, Tesseract
# and ImageMagick. See compose.yaml and docs/reference.md ("Docker").
FROM ubuntu:26.04 AS build
RUN apt-get update \
 && apt-get install -y --no-install-recommends golang-go gcc libc6-dev pkg-config freerdp3-dev ca-certificates git \
 && rm -rf /var/lib/apt/lists/*
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go *.c *.h viewer.html hosts.html ./
COPY fonts ./fonts
ARG VERSION=dev
RUN go vet . && go build -trimpath -ldflags "-X main.version=$VERSION" -o /out/wincontrol .

FROM ubuntu:26.04
RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      libfreerdp-client3-3 openssh-client ffmpeg mesa-va-drivers mesa-vulkan-drivers \
      tesseract-ocr tesseract-ocr-eng imagemagick ca-certificates tzdata \
 && rm -rf /var/lib/apt/lists/*
COPY --from=build /out/wincontrol /usr/local/bin/wincontrol
COPY fonts/OFL.txt /usr/share/doc/wincontrol/font-license.txt
ENTRYPOINT ["wincontrol"]
CMD ["stream"]
