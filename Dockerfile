# A version, not latest: a new toolchain comes as a Dependabot PR.
FROM golang:1.27 AS build
WORKDIR /app
COPY . .
ENV GOOS=linux
ENV CGO_ENABLED=0
RUN go build -ldflags '-w -s' -o server .

# The base of the 4.0 measurement: its OpenSSL and CA bundle are what the
# platforms saw. Python only parses; the root file system stays read-only.
FROM python:3.13-slim@sha256:168d3a5d10f2152f8e8d77b6843ac82c22a846cfefeef7afdf9aa630404e82a7
ARG YTDLP_REQUIREMENTS=engine/requirements.txt
WORKDIR /app
COPY ${YTDLP_REQUIREMENTS} /app/requirements.txt
RUN pip install --no-cache-dir --no-deps --require-hashes --root-user-action=ignore -r /app/requirements.txt
COPY engine/driver.py /app/driver.py
COPY --from=build /app/server /app/server
USER 65534:65534
EXPOSE 50051 8081 8082 8083
CMD ["./server"]
