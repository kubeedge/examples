# MediaMTX + ffmpeg image, plus Python for the control API.
ARG MEDIAMTX_VERSION=1.9.3
FROM bluenviron/mediamtx:${MEDIAMTX_VERSION}-ffmpeg
RUN apk add --no-cache python3
COPY rtsp.py /app/rtsp.py
ENTRYPOINT ["python3", "/app/rtsp.py"]
