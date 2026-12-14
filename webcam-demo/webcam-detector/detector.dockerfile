FROM python:3.12-slim-bookworm
ARG YUNET_URL=https://github.com/opencv/opencv_zoo/raw/main/models/face_detection_yunet/face_detection_yunet_2023mar.onnx
WORKDIR /app
COPY requirements.txt .
RUN pip install --no-cache-dir -r requirements.txt
# YuNet face detection model (~230 KB). The size check catches a Git LFS pointer file.
RUN python -c "import sys,urllib.request; urllib.request.urlretrieve(sys.argv[1], '/app/yunet.onnx')" "$YUNET_URL" \
    && test "$(stat -c %s /app/yunet.onnx)" -gt 100000
COPY detector.py .
ENTRYPOINT ["python", "/app/detector.py"]

