FROM python:3.12-alpine

WORKDIR /app
COPY bridge.py .

# Keine Zusatzpakete: die Brücke nutzt nur die Standardbibliothek.
CMD ["python3", "-u", "bridge.py"]
