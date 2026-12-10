const watchUrl = 'https://youtu.be/e0W4xRaoQG8'
const thumbnail = document.querySelector(`.demo-video a[href="${watchUrl}"]`)

thumbnail?.addEventListener('click', (event) => {
  if (event.defaultPrevented || event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return
  if (!thumbnail.querySelector('img')) return
  if (thumbnail.getBoundingClientRect().width < 200) return

  event.preventDefault()
  const player = document.createElement('iframe')
  player.title = 'Agent Smith demo video (YouTube)'
  player.referrerPolicy = 'strict-origin-when-cross-origin'
  player.allow = 'autoplay; encrypted-media; picture-in-picture; fullscreen'
  player.allowFullscreen = true
  player.src = 'https://www.youtube-nocookie.com/embed/e0W4xRaoQG8?autoplay=1'
  thumbnail.before(player)

  const caption = document.createElement('span')
  caption.textContent = 'Watch on YouTube'
  thumbnail.replaceChildren(caption)
  thumbnail.removeAttribute('aria-label')
  player.focus()
})
