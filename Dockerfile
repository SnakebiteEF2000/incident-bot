# Pinned to the multi-arch index digest; Dependabot keeps it current. CI tests on the same Python minor version.
FROM python:3.15-alpine@sha256:2699b90f4d562a22e2dd076c82f964032f64814204bff36d271a54ba4cc2c7e2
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
