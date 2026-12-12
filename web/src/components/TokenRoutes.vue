<template>
  <svg class="token-routes" viewBox="0 0 800 500" aria-hidden="true" focusable="false">
    <defs>
      <linearGradient id="st-core" x2=".9" y2="1">
        <stop stop-color="#76e8ff" />
        <stop offset=".4" stop-color="#3078ff" />
        <stop offset=".8" stop-color="#3043ef" />
        <stop offset="1" stop-color="#926eff" />
      </linearGradient>
      <linearGradient id="st-glass" x2=".2" y2="1">
        <stop stop-color="#12367b" />
        <stop offset=".68" stop-color="#121f57" />
        <stop offset="1" stop-color="#3464e7" />
      </linearGradient>
      <linearGradient id="st-edge">
        <stop stop-color="#578bff" />
        <stop offset=".08" stop-color="#244fc2" />
        <stop offset=".44" stop-color="#103175" />
        <stop offset=".5" stop-color="#2d69ec" />
        <stop offset=".57" stop-color="#112960" />
        <stop offset=".96" stop-color="#2935bd" />
        <stop offset="1" stop-color="#7e96ff" />
      </linearGradient>
      <linearGradient id="st-light" x2=".6" y2="1">
        <stop stop-color="#9afaff" />
        <stop offset=".55" stop-color="#5984ff" />
        <stop offset="1" stop-color="#cbdaff" />
      </linearGradient>
      <radialGradient id="st-halo">
        <stop stop-color="#146aff" stop-opacity=".64" />
        <stop offset="1" stop-color="#114eff" stop-opacity="0" />
      </radialGradient>
      <pattern id="st-grid" width="40" height="24" patternUnits="userSpaceOnUse">
        <path d="M0 12 20 0 40 12 20 24Z" fill="none" stroke="#6696ff" stroke-opacity=".07" />
        <path d="M0 12h2M20 0v2" stroke="#91c6ff" stroke-opacity=".38" stroke-width="2" />
      </pattern>
      <path id="st-plate" d="M-150-12-20-87Q0-98 20-87L150-12Q170 0 150 12L20 87Q0 98-20 87L-150 12Q-170 0-150-12Z" />
      <path id="st-wall" d="M-160 0H160V17Q160 23 150 29L20 104Q0 115-20 104L-150 29Q-160 23-160 17Z" fill="url(#st-edge)" stroke="#669bff" />
      <g id="st-layer">
        <use href="#st-wall" />
        <use href="#st-plate" fill="url(#st-glass)" stroke="url(#st-light)" stroke-width="1.8" />
        <use href="#st-plate" transform="scale(.92)" fill="none" stroke="#51baff" opacity=".6" />
        <path d="M-143 24l96 55M50 77l48-28" stroke="#7debff" stroke-dasharray="3 5" stroke-width="4" />
      </g>
      <!-- 同一组线路从芯片两侧引出。亮色短线代表分流到不同模型的请求。 -->
      <path id="st-lines" d="M80 5 318-133Q335-143 352-143H423Q443-143 459-153L616-244
        M83-18 260-121Q278-131 278-150V-174Q278-192 297-203L492-316
        M66-38 204-118Q222-128 222-147V-170Q222-188 240-198L411-297
        M102 24 278-78Q295-88 315-88H403Q424-88 444-100L612-197
        M104 42 216-23Q234-33 252-33H373Q393-33 409-23L612 94
        M82 54 189-8Q206-18 225-18H331Q349-18 367-8L557 102
        M62 68 123 33Q140 23 158 23H232Q252 23 269 33L486 158
        M39 83 84 57Q101 47 118 47H176Q197 47 214 57L389 158" />
      <g id="st-network" fill="none">
        <use href="#st-lines" stroke="#5d93fa" stroke-opacity=".4" stroke-width="1.4" />
        <use href="#st-lines" stroke="currentColor" stroke-width="2.5" stroke-dasharray="36 154 12 346" />
        <g fill="currentColor" stroke="#c6f5ff">
          <path d="m290-206 12-7 12 7-12 7Z M319-88l9-5 9 5-9 5Z M302 59l12-7 12 7-12 7Z" />
          <circle cx="222" cy="-156" r="3.5" />
          <circle cx="344" cy="-33" r="3.5" />
          <circle cx="243" cy="74" r="3.5" />
        </g>
      </g>
    </defs>
    <g transform="translate(400 264)">
      <rect x="-720" y="-430" width="1440" height="860" fill="url(#st-grid)" />
      <ellipse rx="400" ry="256" fill="url(#st-halo)" />
      <use href="#st-network" color="#5ce5ff" />
      <use href="#st-network" transform="scale(-1 1)" color="#a09dff" stroke-dashoffset="282" />
      <use href="#st-plate" transform="scale(1.26)" fill="#153bb458" stroke="#497ef1" />
      <use href="#st-layer" />
      <use href="#st-layer" y="-42" />
      <g transform="translate(0 -84)">
        <use href="#st-wall" />
        <use href="#st-plate" fill="url(#st-core)" stroke="#b8e7ff" stroke-width="2.5" />
        <use href="#st-plate" transform="scale(.91)" fill="none" stroke="#caf6ff" opacity=".65" />
        <path fill="white" transform="matrix(12 2 -4 7 -93 -107)" d="M13.2 4.5 7 13.2h4.4l-1 6.3 6.6-9.1h-4.5l.7-5.9Z" />
      </g>
    </g>
  </svg>
</template>

<style scoped>
.token-routes {
  display: block;
  width: 100%;
  max-width: min(920px, 129vh);
  margin: auto;
  overflow: visible;
  mask-image: linear-gradient(transparent, black 22% 72%, transparent 100%);
}
</style>
