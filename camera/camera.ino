// The camera of the stash station: a Seeed XIAO ESP32S3 Sense.
//
// It joins the Wi-Fi, keeps one connection open to the server, and when the
// server says so takes a photo of what is on the tray and sends it there.
// Wi-Fi name, password, server and key are in secrets.h.
//
// Build and flash (arduino-cli, with the esp32 boards installed):
//   arduino-cli compile -b esp32:esp32:XIAO_ESP32S3:PSRAM=opi camera
//   arduino-cli upload  -b esp32:esp32:XIAO_ESP32S3:PSRAM=opi -p <port> camera

#include <WiFi.h>
#include <WiFiClientSecure.h>
#include "esp_camera.h"
#include "secrets.h"

// How the camera is wired on the XIAO ESP32S3 Sense.
static camera_config_t cameraPins() {
  camera_config_t c = {};
  c.pin_pwdn = -1;
  c.pin_reset = -1;
  c.pin_xclk = 10;
  c.pin_sccb_sda = 40;
  c.pin_sccb_scl = 39;
  c.pin_d7 = 48;
  c.pin_d6 = 11;
  c.pin_d5 = 12;
  c.pin_d4 = 14;
  c.pin_d3 = 16;
  c.pin_d2 = 18;
  c.pin_d1 = 17;
  c.pin_d0 = 15;
  c.pin_vsync = 38;
  c.pin_href = 47;
  c.pin_pclk = 13;
  c.xclk_freq_hz = 20000000;
  c.ledc_timer = LEDC_TIMER_0;
  c.ledc_channel = LEDC_CHANNEL_0;
  return c;
}

// The connection to the server: a WebSocket, written out here because it
// takes little and saves a library.
static WiFiClientSecure wire;
static bool linked = false;
static unsigned long lastHeard = 0, lastPing = 0, lastTry = 0;

static const unsigned long PING_EVERY = 25000;    // we say "ping" this often
static const unsigned long SILENCE_LIMIT = 70000; // without a word for this long, connect afresh

static bool startCamera() {
  camera_config_t config = cameraPins();
  config.pixel_format = PIXFORMAT_JPEG;
  // Started at the sensor's largest size so that the driver sets aside
  // enough memory for a picture; a detailed picture at the size we then
  // use can otherwise be larger than its buffer, and is thrown away.
  config.frame_size = FRAMESIZE_QXGA;
  config.jpeg_quality = 12; // lower is better; 12 is fine and far smaller than the best
  config.fb_count = 2; // with two, the newest picture is always at hand
  config.fb_location = CAMERA_FB_IN_PSRAM;
  config.grab_mode = CAMERA_GRAB_LATEST;
  esp_err_t failed = esp_camera_init(&config);
  if (failed) {
    Serial.printf("camera did not start: 0x%x\n", failed);
    return false;
  }
  sensor_t *sensor = esp_camera_sensor_get();
  Serial.printf("camera started, sensor 0x%x\n", sensor ? sensor->id.PID : 0);
  if (sensor) {
    sensor->set_framesize(sensor, FRAMESIZE_UXGA); // 1600 x 1200
    if (sensor->id.PID == OV3660_PID) {
      // as it comes, this sensor's picture is upside down and too vivid
      sensor->set_vflip(sensor, 1);
      sensor->set_brightness(sensor, 1);
      sensor->set_saturation(sensor, -2);
    }
  }
  return true;
}

// Reads from the wire until `wanted` bytes are there or time runs out.
static bool readExactly(uint8_t *into, size_t wanted, unsigned long patience = 5000) {
  unsigned long start = millis();
  size_t have = 0;
  while (have < wanted) {
    int got = wire.read(into + have, wanted - have);
    if (got > 0) {
      have += got;
    } else if (!wire.connected() || millis() - start > patience) {
      return false;
    } else {
      delay(2);
    }
  }
  return true;
}

// Sends one WebSocket message. What a client sends must be scrambled.
static bool send(uint8_t kind, const uint8_t *payload, size_t length) {
  if (length > 125) return false; // we only ever say short things
  uint8_t frame[6 + 125];
  uint8_t mask[4];
  for (auto &m : mask) m = (uint8_t)esp_random();
  frame[0] = 0x80 | kind;
  frame[1] = 0x80 | (uint8_t)length;
  memcpy(frame + 2, mask, 4);
  for (size_t i = 0; i < length; i++) frame[6 + i] = payload[i] ^ mask[i % 4];
  return wire.write(frame, 6 + length) == 6 + length;
}

static bool say(const char *text) { return send(1, (const uint8_t *)text, strlen(text)); }

static void hangUp(const char *why) {
  if (linked) Serial.printf("connection to the server ended: %s\n", why);
  wire.stop();
  linked = false;
}

static bool connectToServer() {
  // The server's certificate is not checked: the camera has no clock and no
  // list of authorities. The connection is still encrypted.
  wire.setInsecure();
  wire.setTimeout(10000); // milliseconds
  if (!wire.connect(STASH_HOST, 443)) return false;
  wire.printf("GET /camera?key=%s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"
              "Sec-WebSocket-Key: c3Rhc2ggY2FtZXJhIG5vbmNl\r\nSec-WebSocket-Version: 13\r\n\r\n",
              DEVICE_KEY, STASH_HOST);
  String status = wire.readStringUntil('\n');
  if (status.indexOf(" 101") < 0) {
    Serial.printf("the server turned the camera away: %s\n", status.c_str());
    wire.stop();
    return false;
  }
  // the rest of the answer's head, up to the empty line
  while (wire.connected()) {
    String line = wire.readStringUntil('\n');
    if (line.length() <= 1) break;
  }
  linked = true;
  lastHeard = lastPing = millis();
  Serial.println("connected to the server");
  return true;
}

// Takes a photo and sends it for capture `id`.
static void photograph(const String &id) {
  unsigned long start = millis();
  Serial.printf("taking a photo for %s\n", id.c_str());
  // The picture waiting in the buffer is from some time ago: drop it and
  // take the next, which is of now.
  camera_fb_t *old = esp_camera_fb_get();
  if (old) esp_camera_fb_return(old);
  camera_fb_t *photo = esp_camera_fb_get();
  if (!photo) {
    Serial.println("the camera gave no picture");
    return;
  }
  unsigned long taken = millis();

  WiFiClientSecure upload;
  upload.setInsecure();
  upload.setTimeout(15000); // milliseconds
  bool sent = false;
  if (upload.connect(STASH_HOST, 443)) {
    upload.setNoDelay(true); // send each piece at once instead of waiting to fill a packet
    unsigned long connected = millis();
    upload.printf("POST /api/captures/%s/photo?key=%s HTTP/1.1\r\nHost: %s\r\nContent-Type: image/jpeg\r\n"
                  "Content-Length: %u\r\nConnection: close\r\n\r\n",
                  id.c_str(), DEVICE_KEY, STASH_HOST, (unsigned)photo->len);
    // In large pieces: every piece waits for the server's nod, so many
    // small ones take several times as long.
    size_t at = 0;
    while (at < photo->len) {
      size_t written = upload.write(photo->buf + at, min((size_t)16384, photo->len - at));
      if (written == 0) break;
      at += written;
    }
    unsigned long written = millis();
    String status = upload.readStringUntil('\n');
    status.trim();
    sent = at == photo->len && status.indexOf(" 20") > 0;
    Serial.printf("photo of %u bytes (%ux%u): taken in %lu ms, connected in %lu ms, sent in %lu ms, answered in %lu ms: %s\n",
                  (unsigned)photo->len, photo->width, photo->height, taken - start, connected - taken,
                  written - connected, millis() - written, status.c_str());
    upload.stop();
  } else {
    Serial.println("could not reach the server with the photo");
  }
  esp_camera_fb_return(photo);
  (void)sent;
}

// Deals with one message from the server, if one has arrived.
static void listen() {
  if (wire.available() < 2) return;
  uint8_t head[2];
  if (!readExactly(head, 2)) return hangUp("lost");
  size_t length = head[1] & 0x7f;
  if (length == 126) {
    uint8_t more[2];
    if (!readExactly(more, 2)) return hangUp("lost");
    length = (more[0] << 8) | more[1];
  } else if (length == 127) {
    return hangUp("a message too long");
  }
  if (length > 2000) return hangUp("a message too long");
  static uint8_t payload[2001];
  if (!readExactly(payload, length)) return hangUp("lost");
  payload[length] = 0;
  lastHeard = millis();

  switch (head[0] & 0x0f) {
    case 1: { // words
      String message((const char *)payload);
      if (message.indexOf("\"type\":\"capture\"") >= 0) {
        int at = message.indexOf("\"id\":\"");
        int end = at < 0 ? -1 : message.indexOf('"', at + 6);
        if (end > 0) photograph(message.substring(at + 6, end));
      }
      break;
    }
    case 9: // ping: answer with the same
      send(10, payload, min(length, (size_t)125));
      break;
    case 8:
      hangUp("the server closed it");
      break;
  }
}

void setup() {
  Serial.begin(115200);
  // give a computer on the cable a moment to start listening
  for (unsigned long start = millis(); !Serial && millis() - start < 3000;) delay(10);
  delay(300);
  Serial.println("stash camera starting");
  bool camera = startCamera();
  if (!camera) Serial.println("carrying on without a camera, to say so over the network");
  WiFi.mode(WIFI_STA);
  WiFi.setSleep(false); // on a cable; awake, a photo is sent faster
  WiFi.begin(WIFI_NAME, WIFI_PASSWORD);
}

void loop() {
  static bool joined = false;
  if (WiFi.status() != WL_CONNECTED) {
    if (joined) Serial.println("lost the Wi-Fi");
    joined = false;
    if (linked) hangUp("no Wi-Fi");
    delay(200);
    return;
  }
  if (!joined) {
    joined = true;
    Serial.printf("joined the Wi-Fi as %s\n", WiFi.localIP().toString().c_str());
  }
  if (!linked) {
    if (millis() - lastTry > 3000 || lastTry == 0) {
      lastTry = millis();
      connectToServer();
    }
    delay(20);
    return;
  }
  if (!wire.connected()) return hangUp("lost");
  listen();
  if (linked && millis() - lastPing > PING_EVERY) {
    lastPing = millis();
    if (!say("{\"type\":\"ping\"}")) hangUp("could not send");
  }
  if (linked && millis() - lastHeard > SILENCE_LIMIT) hangUp("the server went silent");
  delay(5);
}
