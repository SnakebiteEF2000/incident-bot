# Pinned to the multi-arch index digest; Dependabot keeps it current. CI tests on the same Python minor version.
FROM python:3.15-alpine@sha256:13776e2caf0d34b5e76aedb7cec8682d4912b694e2cfda15ec7391124c1d211b
ENV PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1 PYTHONPATH=/app
RUN adduser -D -u 10001 bot
COPY requirements.txt /app/
RUN pip install --no-cache-dir --root-user-action=ignore -r /app/requirements.txt
COPY incident_bot /app/incident_bot
RUN printf '#!/bin/sh\nexec python -m incident_bot "$@"\n' > /usr/local/bin/incident-bot && chmod 755 /usr/local/bin/incident-bot
WORKDIR /data
RUN chown bot /data
USER 10001
EXPOSE 8080
ENTRYPOINT ["incident-bot"]
CMD ["run"]
