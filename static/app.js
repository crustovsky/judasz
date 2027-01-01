import {VideoRTC} from './live/video-rtc.js';

const $ = id => document.getElementById(id);

// Video. go2rtc's player element does the work; this adds status reporting.

function banner(text, bad) {
	$('banner').textContent = text;
	$('banner').classList.toggle('bad', !!bad);
}

class JudaszVideo extends VideoRTC {
	constructor() {
		super();
		this.mode = 'mse';
	}

	oninit() {
		super.oninit();
		this.video.controls = false;
		this.video.muted = true; // browsers only autoplay muted video
		this.video.addEventListener('playing', () => {
			this.failed = false;
			banner('');
		});
	}

	onconnect() {
		const started = super.onconnect();
		if (started && !this.failed) banner('Connecting');
		return started;
	}

	onopen() {
		const modes = super.onopen();
		const seen = this.seen = {bytes: 0, chunks: 0, first: 0, last: 0, texts: [], opened: Date.now()};
		this.ws.addEventListener('message', ev => {
			if (typeof ev.data === 'string') return seen.texts.push(ev.data.slice(0, 90));
			seen.bytes += ev.data.byteLength;
			seen.chunks++;
			seen.last = Date.now() - seen.opened;
			seen.first = seen.first || seen.last;
		});
		this.onmessage['judasz'] = msg => {
			if (msg.type === 'error') this.fail('No video from the camera: ' + msg.value);
		};
		return modes;
	}

	onclose() {
		const reconnecting = super.onclose();
		if (reconnecting && !this.failed) banner('Stream lost. Reconnecting', true);
		return reconnecting;
	}

	// fail shows the problem and starts over. The message stays until video
	// plays.
	fail(text) {
		this.failed = true;
		const v = this.video, b = v.buffered, q = v.getVideoPlaybackQuality ? v.getVideoPlaybackQuality() : {};
		fetch('api/report', {method: 'POST', keepalive: true, body: JSON.stringify({
			text, quality, t: v.currentTime, buffered: b.length ? [b.start(0), b.end(b.length - 1)] : [],
			ready: v.readyState, paused: v.paused, size: v.videoWidth + 'x' + v.videoHeight, error: v.error && v.error.message,
			frames: q.totalVideoFrames, dropped: q.droppedVideoFrames, hidden: document.hidden, agent: navigator.userAgent,
			seen: this.seen, after: this.seen && Date.now() - this.seen.opened, ms: this.mediaSource && this.mediaSource.readyState,
			sb: this.sourceBuffer && this.sourceBuffer.updating, pending: this.pending && this.pending.length,
		})}).catch(() => {});
		banner(text + '. Retrying', true);
		retry();
	}
}
customElements.define('judasz-video', JudaszVideo);

const player = $('video');
let quality = localStorage.getItem('quality') === 'cam_sub' ? 'cam_sub' : 'cam';

// play connects, dropping any connection there is. Waiting for an old one to
// close can take a minute when its data has stopped flowing.
function play(failed = false) {
	player.failed = failed;
	player.ondisconnect();
	player.src = new URL('live/api/ws?src=' + quality, location.href);
	$('quality').textContent = quality === 'cam' ? 'HD' : 'SD';
}
play();

// After a failure: connect again. HD that fails twice in a row is more than
// the connection can carry, so go on in SD.
let fails = 0, healthy = 0;
function retry() {
	healthy = 0;
	if (++fails >= 2 && quality === 'cam' && !$('quality').hidden) {
		fails = 0;
		$('quality').onclick();
		flash('HD keeps stopping, the connection may be too slow. Switched to SD', true);
	} else play(true);
}

// The socket can stay open while the picture freezes. Notice that too.
let lastTime = -1, frozenFor = 0;
setInterval(() => {
	const v = player.video;
	if (document.hidden || !v || player.wsState !== WebSocket.OPEN) return frozenFor = 0;
	// A device that decodes slower than the camera sends drifts ever further
	// behind, until the player drops the part it is showing and freezes.
	const b = v.buffered, live = b.length ? b.end(b.length - 1) : 0;
	if (live - v.currentTime > 8) {
		frozenFor = 0;
		if (quality === 'cam' && !$('quality').hidden) {
			$('quality').onclick();
			flash('This device cannot keep up with HD. Switched to SD', true);
		} else v.currentTime = live - 1;
		return;
	}
	frozenFor = v.currentTime === lastTime ? frozenFor + 1 : 0;
	if (!frozenFor && lastTime >= 0 && ++healthy >= 5) fails = 0; // 20 s of moving picture
	lastTime = v.currentTime;
	if (frozenFor >= 3) {
		frozenFor = 0;
		player.fail('Video has stopped');
	}
}, 4000);

$('sound').onclick = () => {
	const v = player.video;
	v.muted = !v.muted;
	$('sound').textContent = v.muted ? 'Sound off' : 'Sound on';
	$('sound').setAttribute('aria-pressed', !v.muted);
};

$('quality').onclick = () => {
	quality = quality === 'cam' ? 'cam_sub' : 'cam';
	localStorage.setItem('quality', quality);
	play();
};

$('fullscreen').onclick = () => {
	if (document.fullscreenElement) document.exitFullscreen();
	else if ($('stage').requestFullscreen) $('stage').requestFullscreen();
	else if (player.video.webkitEnterFullscreen) player.video.webkitEnterFullscreen(); // iPhone
};

// Pan, tilt, zoom. While a button is held the request repeats; the server
// stops the camera on release, or by itself when the repeats stop coming.

// The notice shows a failed command for a few seconds, otherwise the
// camera's health.
let cameraError = '', flashUntil = 0;

function notice(text, info) {
	$('notice').textContent = text;
	$('notice').hidden = !text;
	$('notice').classList.toggle('info', !!info);
}

// flash shows an error in red, or with info set a plain message in the
// accent colour, such as where the camera is moving to.
function flash(text, info) {
	flashUntil = Date.now() + 4000;
	notice(text, info);
	setTimeout(() => Date.now() >= flashUntil && notice(cameraError), 4100);
}

function send(op, press) {
	return fetch('api/ptz', {method: 'POST', body: new URLSearchParams({op, press}), keepalive: true});
}

let held = null; // {op, press}

async function hold(op) {
	if (held) return;
	const mine = held = {op, press: Date.now() + '-' + Math.random()};
	for (const b of document.querySelectorAll('[data-op]')) b.classList.toggle('held', b.dataset.op === op);
	while (held === mine) {
		const started = Date.now();
		try {
			const res = await send(op, mine.press);
			if (!res.ok) throw new Error(await res.text());
		} catch (err) {
			if (held === mine) {
				flash('Camera did not move: ' + err.message.trim());
				release();
			}
			return;
		}
		await new Promise(done => setTimeout(done, Math.max(0, 150 - (Date.now() - started))));
	}
}

function release() {
	if (!held) return;
	const {press} = held;
	held = null;
	for (const b of document.querySelectorAll('.held')) b.classList.remove('held');
	send('Stop', press).catch(() => {}).then(showZoom); // the server stops by itself if this is lost
}

for (const b of document.querySelectorAll('[data-op]')) {
	b.addEventListener('pointerdown', ev => {
		if (ev.button !== 0) return;
		b.setPointerCapture(ev.pointerId);
		hold(b.dataset.op);
	});
	for (const type of ['pointerup', 'pointercancel', 'lostpointercapture']) b.addEventListener(type, release);
	b.addEventListener('contextmenu', ev => ev.preventDefault());
}

const keys = {ArrowUp: 'Up', ArrowDown: 'Down', ArrowLeft: 'Left', ArrowRight: 'Right', '+': 'ZoomInc', '=': 'ZoomInc', '-': 'ZoomDec'};
let heldKey = null;
addEventListener('keydown', ev => {
	const op = keys[ev.key];
	if (!op || ev.ctrlKey || ev.metaKey || ev.altKey || $('viewer').open) return;
	ev.preventDefault();
	if (ev.repeat || held) return;
	heldKey = ev.key;
	hold(op);
});
addEventListener('keyup', ev => {
	if (ev.key === heldKey) {
		heldKey = null;
		release();
	}
});
addEventListener('blur', release);
addEventListener('pagehide', release);
document.addEventListener('visibilitychange', () => document.hidden && release());

// The zoom slider. It follows the camera, also when the buttons, a saved
// position or someone else zooms, except while it is being dragged.
const zoomLevel = $('zoomlevel');
let zoomTouched = 0;

async function showZoom() {
	if (document.hidden || held || Date.now() - zoomTouched < 3000) return;
	try {
		const res = await fetch('api/zoom');
		if (!res.ok) return;
		const {pos, max} = await res.json();
		if (held || Date.now() - zoomTouched < 3000) return;
		zoomLevel.max = max;
		zoomLevel.value = pos;
	} catch {}
}

zoomLevel.oninput = () => zoomTouched = Date.now();
zoomLevel.onchange = async () => {
	zoomTouched = Date.now();
	try {
		const res = await fetch('api/zoom', {method: 'POST', body: new URLSearchParams({pos: zoomLevel.value})});
		if (!res.ok) throw new Error(await res.text());
	} catch (err) {
		flash('Camera did not zoom: ' + err.message.trim());
		zoomTouched = 0;
		showZoom();
	}
};

// Motion snapshots and camera health.

let shown = '';

async function refresh() {
	if (document.hidden) return;
	let state;
	try {
		state = await (await fetch('api/state')).json();
		cameraError = state.cameraError ? 'Camera is not answering: ' + state.cameraError : '';
	} catch {
		cameraError = 'Judasz is not answering';
	}
	if (Date.now() >= flashUntil) notice(cameraError);
	if (!state) return;
	$('quality').hidden = !state.sub;
	showRecordings(state);
	showDetection(state.paused);
	showPresets(state.presets || []);
	showZoom();

	const ids = state.events.map(e => e.id).join();
	if (ids === shown) return;
	shown = ids;
	$('empty').hidden = state.events.length > 0;
	$('strip').replaceChildren(...state.events.map(e => {
		const li = document.createElement('li');
		const button = document.createElement('button');
		const img = document.createElement('img');
		const time = document.createElement('span');
		const when = new Date(e.time * 1000);
		const today = when.toDateString() === new Date().toDateString();
		img.src = 'api/snap/' + e.id + '?thumb';
		img.loading = 'lazy';
		img.alt = '';
		time.textContent = (today ? '' : when.toLocaleDateString([], {day: 'numeric', month: 'short'}) + ' ') +
			when.toLocaleTimeString([], {hour: '2-digit', minute: '2-digit'});
		button.onclick = () => view('img', 'api/snap/' + e.id);
		button.append(img, time);
		li.append(button);
		return li;
	}));
}

// Motion detection can be paused, for an hour or until resumed. No events,
// clips or alerts meanwhile.
function showDetection(paused) {
	const until = paused && paused.until && new Date(paused.until * 1000);
	$('detectstate').textContent = !paused ? '' : until ?
		'Paused until ' + until.toLocaleTimeString([], {hour: '2-digit', minute: '2-digit'}) + ': no alerts, no clips' :
		'Paused: no alerts, no clips';
	$('detect').classList.toggle('paused', !!paused);
	$('pause1h').hidden = $('pause').hidden = !!paused;
	$('resume').hidden = !paused;
}
const detect = fields => fetch('api/detect', {method: 'POST', body: new URLSearchParams(fields)}).then(async res => {
	if (!res.ok) flash((await res.text()).trim() || 'Request failed');
	refresh();
}, () => flash('Judasz is not answering'));
$('pause1h').onclick = () => detect({op: 'pause', minutes: 60});
$('pause').onclick = () => detect({op: 'pause'});
$('resume').onclick = () => detect({op: 'resume'});

// The viewer shows a snapshot or plays a clip.
function view(kind, src) {
	for (const el of $('viewer').querySelectorAll('img, video')) {
		el.hidden = el.localName !== kind;
		if (el.hidden) el.removeAttribute('src');
		else el.src = src;
	}
	$('viewer').showModal();
}
$('viewer').addEventListener('close', () => $('viewer').querySelector('video').pause());

// Recordings: one clip per motion event, and manual ones from the button.

let clipsShown = '';

function post(url, op) {
	return fetch(url, {method: 'POST', body: new URLSearchParams({op})}).then(async res => {
		if (!res.ok) flash((await res.text()).trim() || 'Request failed');
		refresh();
	}, () => flash('Judasz is not answering'));
}

// Positions: views the camera has stored, with names kept by Judasz.

let presetsShown = '';

function preset(fields, done) {
	return fetch('api/preset', {method: 'POST', body: new URLSearchParams(fields)}).then(async res => {
		if (!res.ok) flash((await res.text()).trim() || 'Request failed');
		else if (done) flash(done, true);
		refresh();
	}, () => flash('Judasz is not answering'));
}

$('savepos').onclick = () => {
	const name = prompt('Name for this view');
	if (name) preset({op: 'save', name}, 'Saved');
};

function showPresets(list) {
	const shown = JSON.stringify(list);
	if (shown === presetsShown) return;
	presetsShown = shown;
	$('presets').replaceChildren(...list.map(p => {
		const li = document.createElement('li');
		const button = (text, action) => {
			const b = document.createElement('button');
			b.textContent = text;
			b.onclick = action;
			return b;
		};
		const go = button(p.name, () => preset({op: 'go', id: p.id}, 'Moving to ' + p.name));
		go.className = 'go';
		li.append(go,
			button('Rename', () => {
				const name = prompt('New name', p.name);
				if (name && name !== p.name) preset({op: 'rename', id: p.id, name});
			}),
			button('Delete', () => confirm('Delete the position ' + p.name + '?') && preset({op: 'delete', id: p.id})));
		return li;
	}));
}

function showRecordings(state) {
	$('record').hidden = $('recordings').hidden = !state.clips;
	if (!state.clips) return;

	const {name, manual} = state.recording;
	$('record').classList.toggle('on', !!name);
	$('record').textContent = !name ? 'Record' : manual ? 'Stop' : 'Recording';
	$('record').disabled = !!name && !manual; // a motion clip ends by itself
	$('record').onclick = () => post('api/record', name ? 'stop' : 'start');

	const shown = JSON.stringify(state.clips);
	if (shown === clipsShown) return;
	clipsShown = shown;
	$('noclips').hidden = state.clips.length > 0;
	$('clips').replaceChildren(...state.clips.map(c => {
		const li = document.createElement('li');
		const what = document.createElement('span');
		const note = document.createElement('small');
		what.className = 'what';
		what.textContent = new Date(c.time * 1000).toLocaleString([], {day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit', second: '2-digit'});
		note.textContent = (c.size / 1e6).toFixed(1) + ' MB' + (c.active ? ', recording' : '') + (c.kept ? ', kept' : '');
		note.className = c.active ? 'live' : c.kept ? 'kept' : '';
		what.append(note);
		const button = (text, action) => {
			const b = document.createElement('button');
			b.textContent = text;
			b.onclick = action;
			return b;
		};
		const url = 'api/rec/' + c.name;
		li.append(what, button('Play', () => view('video', url)));
		if (!c.kept) li.append(button('Keep', () => post(url, 'keep')));
		if (!c.active) li.append(button('Delete', () => confirm('Delete this recording?') && post(url, 'delete')));
		return li;
	}));
}

// The Clip button of an alert opens the page with ?clip=NAME: play it, with
// Keep and Delete for it in the list below.
const linked = new URLSearchParams(location.search).get('clip');
if (linked) {
	history.replaceState(null, '', location.pathname);
	if (/^[\d_-]+\.mp4$/.test(linked)) view('video', 'api/rec/' + linked);
}

refresh();
setInterval(refresh, 5000);
document.addEventListener('visibilitychange', refresh);
