FROM wechatopenai/weknora-docreader:v0.9.0

WORKDIR /app/support-auth
COPY weknora/support-auth/server.py ./server.py
CMD ["/app/.venv/bin/python", "/app/support-auth/server.py"]
