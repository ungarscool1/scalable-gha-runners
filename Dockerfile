FROM --platform=$BUILDPLATFORM golang:1.26 AS build
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/scaler/ cmd/scaler/
COPY internal/ internal/
RUN CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH go build -buildvcs=false -trimpath \
    -tags lambda.norpc -ldflags="-s -w" -o /scaler ./cmd/scaler

FROM public.ecr.aws/lambda/provided:al2023
COPY --from=build /scaler /var/task/scaler
ENTRYPOINT ["/var/task/scaler"]
